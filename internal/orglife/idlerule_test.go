package orglife

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk/recordings"
)

// idleKeeps are the reasons for which an organization is left alone, one at a time.
func (r *idleRig) idleKeeps(t *testing.T) map[string]func(org, owner uuid.UUID) {
	set := func(sql string) func(org, _ uuid.UUID) {
		return func(org, _ uuid.UUID) { r.exec(t, sql, org) }
	}
	aged := func(of func(org uuid.UUID) uuid.UUID, action string) func(org, _ uuid.UUID) {
		return func(org, _ uuid.UUID) {
			r.journal(t, of(org), org, action)
			r.exec(t, "UPDATE audit_event SET created_at = now() - interval '89 days' WHERE action = $1 AND target_id = $2::uuid::text", action, org)
		}
	}
	own, install := func(org uuid.UUID) uuid.UUID { return org }, func(uuid.UUID) uuid.UUID { return uuid.Nil }
	return map[string]func(org, owner uuid.UUID){
		"created 89 days ago": set("UPDATE organization SET created_at = now() - interval '89 days' WHERE id = $1"),
		"suspended":           set("UPDATE organization SET state = 'suspended' WHERE id = $1"),
		"blocked":             set("UPDATE organization SET state = 'blocked' WHERE id = $1"),
		"child of an MSP":     func(org, _ uuid.UUID) { r.exec(t, "UPDATE organization SET parent_id = $2 WHERE id = $1", org, r.a.ID) },
		"has a child":         func(org, _ uuid.UUID) { dbtest.NewChildTenant(t, r.pool, org, "child-"+org.String()[24:]) },
		"no enabled owner": func(org, owner uuid.UUID) {
			dbtest.User(t, r.pool, org, principal.RoleAdmin)
			r.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'admin' WHERE org_id = $1 AND user_id = $2", org, owner)
		},
		"support is there": func(org, _ uuid.UUID) {
			_, request := dbtest.NewSupport(t, r.pool, dbtest.Tenant{ID: org, Name: "idle"})
			dbtest.GrantSupport(t, r.pool, request)
		},
		"paid plan":      func(org, _ uuid.UUID) { r.plans[org] = idlePlan{paid: true} },
		"plan unknown":   func(org, _ uuid.UUID) { r.plans[org] = idlePlan{unknown: errNoAnswer} },
		"has a resource": func(org, _ uuid.UUID) { dbtest.Resource(t, r.pool, org, "srv", nil) },
		"has a gateway":  func(org, _ uuid.UUID) { dbtest.Instance(t, r.pool, org, dbtest.Gateway(t, r.pool, org, "gw")) },
		"has a session":  set("INSERT INTO session (org_id, client_ip, kind) VALUES ($1, '10.0.0.1', 'terminal')"),
		"activity 90 days ago": func(org, owner uuid.UUID) {
			r.exec(t, "INSERT INTO usage_daily (org_id, day, kind, subject_id) VALUES ($1, (now() AT TIME ZONE 'UTC')::date - 90, 'human', $2)", org, owner)
		},
		"browser used 89 days ago": func(org, owner uuid.UUID) {
			r.exec(t, `INSERT INTO user_session (token_hash, user_id, org_id, expires_at, last_seen_at, idp_bound)
				VALUES (uuid_send(gen_random_uuid()), $2, $1, now(), now() - interval '89 days', false)`, org, owner)
		},
		"CLI used 89 days ago": func(org, owner uuid.UUID) {
			r.exec(t, `INSERT INTO cli_session (org_id, user_id, client_id, refresh_hash, last_used_at, expires_at, absolute_expires_at)
				VALUES ($1, $2, 'werbot-cli', uuid_send(gen_random_uuid()), now() - interval '89 days', now(), now())`, org, owner)
		},
		"resumed":                               aged(own, "organization.resume"),
		"restored":                              aged(own, "organization.restore"),
		"detached":                              aged(own, "organization.detach"),
		"resumed, by the installation":          aged(install, "instance.org.resume"),
		"detached, by that of the installation": aged(install, "instance.org.detach"),
	}
}

// TestIdleKeeps: each reason alone keeps an organization, when it is there before the
// letter, while the letter waits, and before the deletion. The same organization without it
// is warned and deleted.
func TestIdleKeeps(t *testing.T) {
	r := newIdleRig(t)
	r.counted(t)
	type kept struct {
		org, owner uuid.UUID
		apply      func(org, owner uuid.UUID)
	}
	orgs := func(d time.Duration) map[string]kept {
		out := map[string]kept{}
		for name, apply := range r.idleKeeps(t) {
			org, owner := r.org(t, d)
			out[name] = kept{org, owner, apply}
		}
		org, owner := r.org(t, d)
		out["control"] = kept{org, owner, func(uuid.UUID, uuid.UUID) {}}
		return out
	}

	due := orgs(IdleAfter + day)
	r.run(t)
	for name, k := range due {
		require.NoError(t, r.deliver(t, k.org, k.owner), name)
		require.Len(t, r.letters[k.org], 1, name)
	}
	r.later(t, IdleNotice+day)
	waiting := orgs(IdleAfter + day)
	r.run(t)
	for name, k := range due {
		require.Equal(t, "pending_deletion", r.state(t, k.org), "control: %s", name)
	}
	for name, k := range waiting {
		k.apply(k.org, k.owner)
		err := r.deliver(t, k.org, k.owner)
		assert.Equal(t, name == "control", len(r.letters[k.org]) == 1, "while the letter waits: %s: %v", name, err)
		assert.Equal(t, name == "control", r.events(t, k.org, "organization.idle_notice") == 1, name)
	}

	due, before := orgs(IdleAfter+day), orgs(IdleAfter+day)
	states := map[string]string{}
	for name, k := range before {
		k.apply(k.org, k.owner)
		states[name] = r.state(t, k.org)
	}
	r.run(t)
	for name, k := range before {
		assert.Equal(t, name == "control", len(r.queued(t, k.org)) == 1, "before the letter: %s", name)
		assert.Equal(t, states[name], r.state(t, k.org), name)
	}
	for name, k := range due {
		require.NoError(t, r.deliver(t, k.org, k.owner), name)
	}
	r.later(t, IdleNotice+day)
	for _, k := range due {
		k.apply(k.org, k.owner)
	}
	states["control"] = "pending_deletion"
	r.run(t)
	for name, k := range due {
		assert.Equal(t, states[name], r.state(t, k.org), "before the deletion: %s", name)
	}
}

// TestIdleRecheckedUnderLock: what comes after the selection counts too, for the deletion
// itself asks everything again with the organization locked: a resource, a letter that is on
// its way again, a plan that changes before the end. So does a letter that is not old enough.
func TestIdleRecheckedUnderLock(t *testing.T) {
	r := newIdleRig(t)
	r.counted(t)
	for name, change := range map[string]func(org uuid.UUID) (undo func()){
		"resource": func(org uuid.UUID) func() {
			id := dbtest.Resource(t, r.pool, org, "srv", nil)
			return func() { r.exec(t, "DELETE FROM resource WHERE id = $1", id) }
		},
		"letter on its way": func(org uuid.UUID) func() {
			_, err := r.client.Insert(t.Context(), IdleNoticeArgs{Org: org, User: uuid.New()}, nil)
			require.NoError(t, err)
			return func() {
				r.exec(t, "DELETE FROM river_job WHERE finalized_at IS NULL AND args->>'org_id' = $1::uuid::text", org)
			}
		},
		"letter too young": func(org uuid.UUID) func() {
			r.exec(t, "UPDATE audit_event SET created_at = created_at + interval '1 day' WHERE org_id = $1", org)
			return func() {
				r.exec(t, "UPDATE audit_event SET created_at = created_at - interval '1 day' WHERE org_id = $1", org)
			}
		},
		"no letter": func(org uuid.UUID) func() {
			r.exec(t, "UPDATE audit_event SET action = 'x' WHERE org_id = $1", org)
			return func() { r.exec(t, "UPDATE audit_event SET action = 'organization.idle_notice' WHERE org_id = $1", org) }
		},
		"plan out of date": func(org uuid.UUID) func() {
			r.plans[org] = idlePlan{outOfDate: errNoAnswer}
			return func() { delete(r.plans, org) }
		},
	} {
		org, owner := r.org(t, IdleAfter+day)
		r.warned(t, org, owner)
		selected := idleOrg{id: org, stage: idleDue}
		rows := dbtest.Rows(t, r.sys, org)
		undo := change(org)
		worked, err := r.idle.take(t.Context(), selected)
		assert.False(t, worked, name)
		assert.Error(t, err, name)
		assert.Equal(t, "active", r.state(t, org), name)
		undo()
		assert.Equal(t, rows, dbtest.Rows(t, r.sys, org), "%s: in one transaction", name)
		worked, err = r.idle.take(t.Context(), selected)
		require.NoError(t, err, name)
		assert.True(t, worked, "control: %s", name)
		assert.Equal(t, "pending_deletion", r.state(t, org), "control: %s", name)
	}
}

// TestIdleHeld: a legal hold, holds that cannot be read, no other organization with an
// owner, and the signing key of the installation keep an idle organization: no letter, no deletion, a line in the log.
func TestIdleHeld(t *testing.T) {
	r := newIdleRig(t)
	r.counted(t)
	org, owner := r.org(t, IdleAfter+day)
	free, _ := r.org(t, IdleAfter+day)
	held := func(int) ([]recordings.Window, error) { return []recordings.Window{{OrgID: org}}, nil }
	r.holds = held
	r.run(t)
	assert.Empty(t, r.queued(t, org))
	assert.Len(t, r.queued(t, free), 1, "the other one")
	assert.Contains(t, r.log.String(), "active legal hold")
	r.holds = nil
	r.warned(t, org, owner)
	for name, holds := range map[string]func(int) ([]recordings.Window, error){
		"held": held, "unread": func(int) ([]recordings.Window, error) { return nil, errNoAnswer },
	} {
		r.holds = holds
		r.run(t)
		assert.Equal(t, "active", r.state(t, org), name)
	}
	r.holds = nil
	const others = "UPDATE membership SET disabled_at = CASE WHEN $2 THEN now() END, disabled_reason = CASE WHEN $2 THEN 'admin' END WHERE org_id <> $1 AND role = 'owner'"
	r.exec(t, others, org, true)
	r.run(t)
	assert.Equal(t, "active", r.state(t, org), "the last organization with an owner")
	r.exec(t, others, org, false)
	r.exec(t, "INSERT INTO oauth_signing_key (id, org_id, key_store, key_ref, public_jwk) VALUES (1, $1, 'kms', 'k', '{}')", org)
	r.run(t)
	assert.Equal(t, "active", r.state(t, org), "it signs for the installation")
	r.exec(t, "DELETE FROM oauth_signing_key")
	r.run(t)
	assert.Equal(t, "pending_deletion", r.state(t, org), "control")
}
