package orglife

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

const (
	day       = 24 * time.Hour
	blocked   = "organization.purge_blocked "
	purgedOrg = "organization.purged"
	// signingKey makes the key store of the organization $A sign for the installation.
	signingKey = "INSERT INTO oauth_signing_key (id, ciphertext, key_id, public_jwk, org_id) VALUES (1, 'x', 'x', '{}', $A)"
	// childOf gives the organization $A a child, and childless takes it away again.
	childOf   = "INSERT INTO organization (name, parent_id) VALUES ('child', $A)"
	childless = "DELETE FROM organization WHERE parent_id = $A"
)

// TestPurgeBlocked: whatever forbids the purge leaves A as it is, all of it, and is told
// once a day with its reason. What does not end by itself moves the date; what could
// not be read is asked again in the next hour. Once it is over the purge comes.
func TestPurgeBlocked(t *testing.T) {
	t.Parallel()
	hold := func(org uuid.UUID) func(*testing.T, *purgerRig) {
		return func(_ *testing.T, r *purgerRig) {
			r.holds = func(int) ([]recordings.Window, error) { return []recordings.Window{{OrgID: org}}, nil }
		}
	}
	noHold := func(_ *testing.T, r *purgerRig) { r.holds = nil }
	bucket := func(refuse func(*http.Request) bool) func(*testing.T, *purgerRig) {
		return func(_ *testing.T, r *purgerRig) {
			r.fake.Intercept = func(w http.ResponseWriter, req *http.Request) bool {
				if refuse(req) {
					fakes3.Error(w, http.StatusForbidden, "AccessDenied")
					return true
				}
				return false
			}
		}
	}
	works := func(_ *testing.T, r *purgerRig) { r.fake.Intercept = nil }
	sql := func(statement string) func(*testing.T, *purgerRig) {
		return func(t *testing.T, r *purgerRig) {
			r.exec(t, strings.ReplaceAll(statement, "$A", "'"+r.a.ID.String()+"'"))
		}
	}
	ddl := func(statement string) func(*testing.T, *purgerRig) {
		return func(t *testing.T, r *purgerRig) { r.migrate(t, statement) }
	}
	for name, c := range map[string]struct {
		reason    string
		waits     int // hours
		set, over func(*testing.T, *purgerRig)
	}{
		"legal hold":                            {"legal_hold", 24, func(t *testing.T, r *purgerRig) { hold(r.a.ID)(t, r) }, noHold},
		"legal hold of an unknown organization": {"legal_hold", 24, hold(uuid.Nil), noHold},
		"legal hold set since the first look": {"legal_hold", 24, func(_ *testing.T, r *purgerRig) {
			r.holds = func(look int) ([]recordings.Window, error) {
				if look == 1 {
					return nil, nil
				}
				return []recordings.Window{{OrgID: r.a.ID}}, nil
			}
		}, noHold},
		"holds that cannot be read": {"legal_holds_unreadable", 0, func(_ *testing.T, r *purgerRig) {
			r.holds = func(int) ([]recordings.Window, error) { return nil, errors.New("broken") }
		}, noHold},
		"holds that cannot be read under the lock": {"legal_holds_unreadable", 0, func(_ *testing.T, r *purgerRig) {
			r.holds = func(look int) ([]recordings.Window, error) {
				if look == 1 {
					return nil, nil
				}
				return nil, errors.New("broken")
			}
		}, noHold},
		"holds that do not answer": {"legal_holds_unreadable", 0, func(_ *testing.T, r *purgerRig) {
			r.purger.holdsWait = 100 * time.Millisecond
			r.purger.deps.Holds = func(ctx context.Context) ([]recordings.Window, error) { <-ctx.Done(); return nil, ctx.Err() }
		}, func(_ *testing.T, r *purgerRig) { r.purger = r.newPurger(r.stores) }},
		"retention": {"retention", 240, sql("UPDATE recording SET retain_until = now() + interval '10 days' WHERE org_id = $A"),
			sql("UPDATE recording SET retain_until = now() WHERE org_id = $A")},
		"retention that cannot be read": {"retention_unreadable", 0, bucket(func(req *http.Request) bool { return req.URL.Query().Has("object-lock") }), works},
		"last organization of an instance admin": {"last_admin_organization", 24, sql("UPDATE users u SET instance_admin = EXISTS (SELECT 1 FROM membership WHERE user_id = u.id AND org_id = $A)"),
			sql("UPDATE users u SET instance_admin = NOT EXISTS (SELECT 1 FROM membership WHERE user_id = u.id AND org_id = $A)")},
		"the instance admin of the others is disabled": {"last_admin_organization", 24, func(t *testing.T, r *purgerRig) {
			r.exec(t, "UPDATE users SET instance_admin = id IN ($1, $2)", r.a.Owner, r.b.Admin)
			r.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'admin' WHERE user_id = $1", r.b.Admin)
		}, sql("UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE org_id <> $A")},
		"child organization":        {"child_organizations", 24, sql(childOf), sql(childless)},
		"key of the installation":   {"signing_key", 24, sql(signingKey), sql("DELETE FROM oauth_signing_key")},
		"no right to list versions": {"storage", 0, bucket(func(req *http.Request) bool { return req.URL.Query().Has("versions") }), works},
		"no right to list objects":  {"storage", 0, bucket(func(req *http.Request) bool { return req.URL.Query().Has("list-type") }), works},
		"export that waits":         {"export_running", 0, sql("INSERT INTO org_export (org_id) VALUES ($A)"), sql("UPDATE org_export SET status = 'failed', failure_code = 'x' WHERE org_id = $A AND status = 'pending'")},
		"export that runs": {"export_running", 0, sql("INSERT INTO org_export (org_id, status) VALUES ($A, 'running')"),
			sql("UPDATE org_export SET status = 'failed', failure_code = 'x' WHERE org_id = $A AND status = 'running'")},
		"table that nobody decided about": {"tables", 0, ddl("CREATE TABLE mod_x (org_id uuid)"), ddl("DROP TABLE mod_x")},
		"table that keeps accounts":       {"tables", 0, ddl("CREATE TABLE mod_x (user_id uuid REFERENCES users)"), ddl("DROP TABLE mod_x")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPurgerRig(t)
			c.set(t, r)
			before, others := r.rig.named(t, r.a.ID), r.others(t)
			hindered := func(want ...string) {
				t.Helper()
				r.looks = 0
				require.False(t, r.run(t))
				require.False(t, r.begun(t))
				require.Equal(t, c.waits, r.left(t))
				require.Equal(t, append([]string{}, want...), r.events(t))
				require.Equal(t, before, r.rig.named(t, r.a.ID))
				require.Equal(t, 6, r.ofA())
				require.Equal(t, 1, r.jobs(t, r.a))
				require.Equal(t, others, r.others(t))
			}
			hindered(blocked + c.reason)
			assert.Equal(t, 1, strings.Count(r.log.String(), "reason="+c.reason), r.log.String())
			if c.waits == 0 {
				hindered() // an hour later it is the same, and nobody hears of it
				assert.Equal(t, 1, strings.Count(r.log.String(), "reason="+c.reason))
			}
			if c.waits < 25 {
				r.later(t, time.Duration(max(c.waits, 24))*time.Hour)
				hindered(blocked + c.reason)
			}

			c.over(t, r)
			if c.waits > 0 {
				require.False(t, r.run(t))
				require.False(t, r.gone(t), "the date has not come")
				r.later(t, time.Duration(c.waits)*time.Hour)
			}
			require.False(t, r.run(t))
			r.requirePurged(t)
			assert.Equal(t, []string{purgedOrg}, r.events(t))
		})
	}
}

// TestPurgeOnlyWhenDue: an organization that is active, suspended or restored stays,
// and so does one whose date has not come, also when it was due when the run began.
func TestPurgeOnlyWhenDue(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	ofB, before := r.rig.named(t, r.b.ID), r.rig.named(t, r.a.ID)
	set := func(set string) { t.Helper(); r.exec(t, "UPDATE organization SET "+set+" WHERE id = $1", r.a.ID) }
	for _, state := range []string{"state = 'active', purge_after = NULL", "state = 'suspended', purge_after = NULL",
		"state = 'pending_deletion', purge_after = now() + interval '1 minute'"} {
		r.holds = nil
		set(state)
		require.False(t, r.run(t))
		assert.False(t, r.purger.purge(t.Context(), r.a.ID), "the list was read before")
		r.requireUntouched(t, before, state)

		for _, held := range [][]recordings.Window{nil, {{OrgID: r.a.ID}}} {
			r.due(t, r.a)
			r.looks, r.holds = 0, func(look int) ([]recordings.Window, error) {
				if look == 1 {
					set(state)
				}
				return held, nil
			}
			require.False(t, r.run(t))
			r.requireUntouched(t, before, "meanwhile: "+state)
		}
	}
	assert.Empty(t, r.events(t))
	assert.Equal(t, ofB, r.rig.named(t, r.b.ID))

	r.holds = nil
	assert.False(t, r.purger.purge(t.Context(), uuid.Nil), "no organization")
	assert.False(t, r.purger.purge(t.Context(), uuid.New()), "one that is gone")
	r.requireUntouched(t, before, "no organization")
}

// TestPurgeContinuesAfterOrgFailure: an organization that cannot be purged, or needs
// another run, keeps no other one from it, whichever comes first.
func TestPurgeContinuesAfterOrgFailure(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	stay, held := []uuid.UUID{r.a.ID, r.b.ID}, []recordings.Window{{OrgID: r.a.ID}}
	for i := range 12 {
		org := one[uuid.UUID](t, r.rig, `INSERT INTO organization (name, state, purge_after) VALUES ('x', 'pending_deletion', now()) RETURNING id`)
		switch i % 3 {
		case 0:
			held = append(held, recordings.Window{OrgID: org})
		case 1:
			r.job(t, dbtest.Tenant{ID: org}, "running")
		case 2:
			continue
		}
		stay = append(stay, org)
	}
	r.holds = func(int) ([]recordings.Window, error) { return held, nil }
	require.True(t, r.run(t))
	assert.ElementsMatch(t, stay, one[[]uuid.UUID](t, r.rig, "SELECT array_agg(id) FROM organization"))
}

// TestPurgeHoldBetweenSteps: a hold that is set, or cannot be read, after the purge
// began stops it before the next step, whichever that is; the date moves a day, the
// organization stays under purge, and when the hold goes the rest follows.
func TestPurgeHoldBetweenSteps(t *testing.T) {
	t.Parallel()
	const looksOfBegin = 2
	steps := len((&purgeRun{Purger: &Purger{}}).steps())
	for step := range steps + 1 { // the last look is that of the last transaction
		for name, c := range map[string]struct {
			err    error
			reason string
			waits  int
		}{"hold": {nil, "legal_hold", 24}, "unreadable": {errors.New("broken"), "legal_holds_unreadable", 0}} {
			t.Run(name+string(rune('0'+step)), func(t *testing.T) {
				t.Parallel()
				r := newPurgerRig(t)
				others := r.others(t)
				r.holds = func(look int) ([]recordings.Window, error) {
					if look <= looksOfBegin+step {
						return nil, nil
					}
					return []recordings.Window{{OrgID: r.a.ID}}, c.err
				}
				require.False(t, r.run(t))
				require.True(t, r.begun(t))
				assert.Equal(t, []string{blocked + c.reason}, r.events(t))
				assert.Equal(t, c.waits, r.left(t))
				assert.Equal(t, step < 2, r.ofA() == 6, "objects")
				assert.Equal(t, step < 3, r.jobs(t, r.a) == 1, "jobs")
				assert.Equal(t, step < 4, r.rig.named(t, r.a.ID)["org_key"] == 1, "key")
				assert.Equal(t, step < 5, r.rig.named(t, r.a.ID)["session"] == 1, "rows")
				assert.Equal(t, 3, r.rig.named(t, r.a.ID)["membership"], "members")

				looks := r.looks
				r.later(t, 0)
				if c.waits > 0 {
					require.False(t, r.run(t))
					assert.Equal(t, looks, r.looks, "nobody asks before the date")
					r.later(t, day)
				}
				r.holds = nil
				require.False(t, r.run(t))
				r.requirePurged(t)
				assert.Equal(t, others, r.others(t))
			})
		}
	}
}

// TestPurgeAsksAgainWhenItGoesOn: a purge that began asks for the key of the
// installation and the last instance admin again, but not for the retention, which it
// has passed.
func TestPurgeAsksAgainWhenItGoesOn(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	broken := errors.New("broken")
	r.hooks = []purgeTestHook{{module: "m", do: func(context.Context, uuid.UUID) error { return broken }}}
	run := func(want ...string) {
		t.Helper()
		require.False(t, r.run(t))
		require.Equal(t, want, r.events(t))
		require.Equal(t, 6, r.ofA())
		if r.left(t) > 0 {
			r.later(t, day)
		}
	}
	run(blocked + "module_hook")
	broken = nil
	r.exec(t, strings.ReplaceAll(signingKey, "$A", "'"+r.a.ID.String()+"'"))
	run(blocked + "signing_key")
	r.exec(t, "DELETE FROM oauth_signing_key")
	r.exec(t, "UPDATE users SET instance_admin = id = $1", r.a.Owner)
	run(blocked + "last_admin_organization")
	r.exec(t, "UPDATE users SET instance_admin = id = $1", r.b.Owner)
	r.exec(t, "UPDATE recording SET retain_until = now() + interval '10 days'")
	require.False(t, r.run(t))
	r.requirePurged(t)
	assert.True(t, slices.Equal([]string{purgedOrg}, r.events(t)))
}
