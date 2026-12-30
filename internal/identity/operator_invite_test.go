package identity

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// lockedOutStand is an ownerStand whose provider is off and of whose owners none has a
// password: nobody can manage the organization. B is the same with a password.
type lockedOutStand struct {
	*ownerStand
	mails *dbtest.Mails
}

func newLockedOutStand(t *testing.T) *lockedOutStand {
	t.Helper()
	s := &lockedOutStand{ownerStand: newOwnerStand(t), mails: &dbtest.Mails{}}
	s.svc.emails, s.svc.cfg.MailDelivery = s.mails, true
	s.exec(t, "UPDATE users SET password_hash = '' WHERE id = $1", s.bob)
	s.exec(t, "UPDATE idp_oidc SET enabled = false WHERE id = $1", s.idp)
	return s
}

func (s *lockedOutStand) invite(email string) (OperatorInvite, error) {
	return s.svc.InviteOwnerByOperator(context.Background(), s.org, email)
}

// events are the data of the member.invite events of orgID.
func (s *lockedOutStand) events(t *testing.T, orgID uuid.UUID) (out []map[string]any) {
	t.Helper()
	rows, err := s.pool.Query(t.Context(), "SELECT data FROM audit_event WHERE org_id = $1 AND action = 'member.invite' AND actor_kind = 'system' AND actor_user_id IS NULL", orgID)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var data map[string]any
		require.NoError(t, rows.Scan(&raw))
		require.NoError(t, json.Unmarshal(raw, &data))
		out = append(out, data)
	}
	return out
}

// accept accepts the newest invitation as somebody without an account and returns the session token.
func (s *lockedOutStand) accept(t *testing.T, login string) (string, error) {
	t.Helper()
	sent := s.mails.Of("invite")
	require.NotEmpty(t, sent)
	return s.svc.AcceptInvite(context.Background(), AcceptInput{Token: strings.TrimPrefix(sent[len(sent)-1].Data["url"], inviteURLPrefix),
		Login: login, Name: "Nina", Password: testPassword}, "test")
}

// TestOperatorInvitesOwner: the new owner signs in with the password they set, also while
// the organization requires SSO, which stays on. The owners keep their rows and hear of it.
func TestOperatorInvitesOwner(t *testing.T) {
	for name, tc := range map[string]struct {
		set    string
		reason string
		owners int
	}{
		"no way to sign in":   {"SELECT $1::uuid", "no_sign_in", 2},
		"the owners disabled": {"UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND role = 'owner'", "owners_disabled", 2},
		"no owner":            {"UPDATE membership SET role = 'admin' WHERE org_id = $1 AND role = 'owner'", "no_owner", 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLockedOutStand(t)
			s.exec(t, tc.set, s.org)
			s.exec(t, "UPDATE org_setting SET sso_enforced = true WHERE org_id = $1", s.org)
			const former = `SELECT count(*) FROM membership WHERE org_id = $1 AND user_id IN ($2, $3) AND (role, disabled_at IS NULL) IN (
				SELECT role, disabled_at IS NULL FROM membership WHERE org_id = $1 AND user_id = $2)`
			require.Equal(t, 2, count(t, s.pool, former, s.org, s.alice, s.bob))
			role, disabled := memberRole(t, s.pool, s.org, s.alice), count(t, s.pool, "SELECT count(*) FROM membership WHERE disabled_at IS NOT NULL")

			got, err := s.invite(" Nina@example.com ")
			require.NoError(t, err)
			assert.Equal(t, OperatorInvite{OrgName: "Acme", Reason: tc.reason, Owners: tc.owners}, got)
			assert.Equal(t, []map[string]any{{"email": "nina@example.com", "role": "owner", "reason": tc.reason, "via": "werbot-server"}}, s.events(t, s.org))
			told := s.mails.Of("owner_invited")
			var to []string
			for _, m := range told {
				to = append(to, m.To)
				assert.Equal(t, [3]string{"Acme", "nina@example.com", tc.reason}, [3]string{m.Data["org"], m.Data["email"], m.Data["reason"]})
				assert.NotEmpty(t, m.Data["at"])
			}
			if tc.owners > 0 {
				assert.ElementsMatch(t, []string{"alice@example.com", "bob@example.com"}, to, "before anybody accepts")
			} else {
				assert.Empty(t, to)
			}

			token, err := s.accept(t, "nina")
			require.NoError(t, err)
			p, err := s.svc.AuthenticateSession(t.Context(), token)
			require.NoError(t, err)
			assert.Equal(t, [2]string{s.org.String(), principal.RoleOwner}, [2]string{p.OrgID.String(), p.Role})
			res, err := s.svc.Login(t.Context(), "nina@example.com", testPassword, "test")
			require.NoError(t, err, "and signs in again under sso_enforced")
			assert.NotEmpty(t, res.Token)
			assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM org_setting WHERE org_id = $1 AND sso_enforced", s.org), "the setting stays")
			assert.Equal(t, role, memberRole(t, s.pool, s.org, s.alice))
			assert.Equal(t, disabled, count(t, s.pool, "SELECT count(*) FROM membership WHERE disabled_at IS NOT NULL"), "nobody is enabled")
			assert.Empty(t, s.events(t, s.b), "B")

			_, err = s.invite("second@example.com")
			require.ErrorIs(t, err, errOwnerSignsIn, "now an owner can sign in")
		})
	}
}

// TestOperatorInviteRefused: every refusal leaves no invitation, email or event.
func TestOperatorInviteRefused(t *testing.T) {
	down := errors.New("no answer")
	session := func(t *testing.T, s *lockedOutStand, user, org uuid.UUID, bound bool, expires string) {
		s.exec(t, "INSERT INTO user_session (token_hash, user_id, org_id, expires_at, idp_bound) VALUES ($1, $2, $3, now() + $4::interval, $5)",
			[]byte(uuid.NewString()), user, org, expires, bound)
	}
	joinB := func(t *testing.T, s *lockedOutStand) {
		s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.b, s.alice)
	}
	for name, tc := range map[string]struct {
		set  func(t *testing.T, s *lockedOutStand)
		want error // nil: it works
	}{
		"control": {func(*testing.T, *lockedOutStand) {}, nil},
		"an owner has a password": {func(t *testing.T, s *lockedOutStand) {
			s.exec(t, "UPDATE users SET password_hash = 'x' WHERE id = $1", s.bob)
		}, errOwnerSignsIn},
		"a member has a password": {func(t *testing.T, s *lockedOutStand) {
			require.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM users WHERE id = $1 AND password_hash <> ''", s.joe))
		}, nil},
		"a provider": {func(t *testing.T, s *lockedOutStand) {
			s.exec(t, "UPDATE idp_oidc SET enabled = true WHERE id = $1", s.idp)
		}, errOwnerSignsIn},
		"a provider of a module": {func(_ *testing.T, s *lockedOutStand) {
			s.conn.of[s.org] = []sdk.IdPInfo{{ID: uuid.New()}}
		}, errOwnerSignsIn},
		"a provider of the verified home": {func(t *testing.T, s *lockedOutStand) {
			s.home(t)
		}, errOwnerSignsIn},
		"the verified home is being deleted":      {func(t *testing.T, s *lockedOutStand) { s.home(t); s.purging(t) }, nil},
		"a provider of a home without the domain": {joinB, nil},
		"a module does not answer":                {func(_ *testing.T, s *lockedOutStand) { s.conn.err = down }, down},
		"an open session":                         {func(t *testing.T, s *lockedOutStand) { session(t, s, s.alice, s.org, true, "1 hour") }, errOwnerSignedIn},
		"a session that can switch": {func(t *testing.T, s *lockedOutStand) {
			joinB(t, s)
			session(t, s, s.alice, s.b, false, "1 hour")
		}, errOwnerSignedIn},
		"a session bound to B": {func(t *testing.T, s *lockedOutStand) {
			joinB(t, s)
			session(t, s, s.alice, s.b, true, "1 hour")
		}, nil},
		"an expired session":    {func(t *testing.T, s *lockedOutStand) { session(t, s, s.alice, s.org, false, "-1 hour") }, nil},
		"a session of a member": {func(t *testing.T, s *lockedOutStand) { session(t, s, s.joe, s.org, false, "1 hour") }, nil},
		"a CLI session": {func(t *testing.T, s *lockedOutStand) {
			s.exec(t, `INSERT INTO cli_session (org_id, user_id, client_id, refresh_hash, expires_at, absolute_expires_at)
				VALUES ($1, $2, 'cli', $3, now() + interval '1 hour', now() + interval '1 hour')`, s.org, s.alice, []byte(uuid.NewString()))
		}, errOwnerSignedIn},
		"suspended": {func(t *testing.T, s *lockedOutStand) {
			s.exec(t, "UPDATE organization SET state = 'suspended' WHERE id = $1", s.org)
		}, orgstate.ErrSuspended},
		"pending deletion": {func(t *testing.T, s *lockedOutStand) {
			s.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now() + interval '7 days' WHERE id = $1", s.org)
		}, orgstate.ErrPendingDeletion},
		"no organization":   {func(_ *testing.T, s *lockedOutStand) { s.org = uuid.New() }, apperr.ErrNotFound},
		"no email delivery": {func(_ *testing.T, s *lockedOutStand) { s.svc.cfg.MailDelivery = false }, errNoMailDelivery},
		"an account without a password": {func(t *testing.T, s *lockedOutStand) {
			s.exec(t, "UPDATE users SET email = 'nina@example.com' WHERE login = 'alice-b'")
		}, errNoPassword},
		"a member": {func(t *testing.T, s *lockedOutStand) {
			s.exec(t, "UPDATE users SET email = 'nina@example.com' WHERE id = $1", s.joe)
		}, apperr.ErrAlreadyExists},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLockedOutStand(t)
			tc.set(t, s)
			before := s.state(t)
			_, err := s.invite("nina@example.com")
			if tc.want == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.want)
			assert.Equal(t, before, s.state(t))
			assert.Empty(t, s.mails.Sent())
			assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM one_time_token"))
		})
	}
}

// TestOperatorInvitePassesFullPlan: the invited owner needs no place in the plan while no
// owner can sign in; of two of them one passes. A member does not.
func TestOperatorInvitePassesFullPlan(t *testing.T) {
	s, plan := newLockedOutStand(t), newPlannedService(t)
	plan.allow[s.org] = 1
	s.svc.cfg.PlanLimits = limits.New(plan.plans)
	var tokens []string
	for _, email := range []string{"nina@example.com", "olaf@example.com"} {
		_, err := s.invite(email)
		require.NoError(t, err)
		sent := s.mails.Of("invite")
		tokens = append(tokens, strings.TrimPrefix(sent[len(sent)-1].Data["url"], inviteURLPrefix))
	}
	join := func(token, login string) error {
		_, err := s.svc.AcceptInvite(t.Context(), AcceptInput{Token: token, Login: login, Name: login, Password: testPassword}, "test")
		return err
	}
	require.NoError(t, join(tokens[0], "nina"))
	require.ErrorIs(t, join(tokens[1], "olaf"), sdk.ErrLimitReached, "nina can sign in")
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM users WHERE login IN ('nina', 'olaf')"))
}

// TestInviteOwnerAsOperator: the invitation and its event name nobody, whoever asks.
func TestInviteOwnerAsOperator(t *testing.T) {
	svc, pool, q := newTestService(t)
	acme := seedOrg(t, pool, "Acme")
	seedUser(t, pool, acme, "alice", principal.RoleMember)
	signedIn, _ := loginCtx(t, svc, "alice")
	alice, _ := principal.From(signedIn)
	ctx := principal.With(ipCtx("203.0.113.7"), alice)
	org := createOrg(t, svc, "New", uuid.Nil)
	before := count(t, pool, "SELECT count(*) FROM audit_event WHERE org_id = $1", acme)
	invite := func(org uuid.UUID, email string) error {
		return asInstance(ctx, svc, func(tx pgx.Tx) error { return svc.InviteOwnerAsOperator(ctx, tx, org, email) })
	}

	require.NoError(t, invite(org, " Bob@Example.com "))
	require.Len(t, q.Sent(), 1)
	mail := q.Sent()[0]
	raw, ok := strings.CutPrefix(mail.Data["url"], inviteURLPrefix)
	require.True(t, ok, mail.Data["url"])
	assert.Equal(t, dbtest.Mail{To: "bob@example.com", Template: "invite",
		Data: map[string]string{"url": mail.Data["url"], "org": "New", "inviter": "The operator of the server"}}, mail)
	assert.Equal(t, 1, count(t, pool, `SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'member.invite'
		AND actor_kind = 'system' AND actor_user_id IS NULL AND ip IS NULL AND data = '{"email": "bob@example.com", "role": "owner"}'`, org))

	_, err := svc.AcceptInvite(t.Context(), AcceptInput{Token: raw, Login: "bob", Name: "Bob", Password: testPassword}, "test")
	require.NoError(t, err)
	assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM membership WHERE org_id = $1 AND role = 'owner'", org))

	require.ErrorIs(t, invite(org, "bob@example.com"), apperr.ErrAlreadyExists)
	require.ErrorIs(t, invite(uuid.New(), "bob@example.com"), apperr.ErrNotFound)
	assert.Len(t, q.Sent(), 1, "a refused invitation sends nothing")
	assert.Equal(t, before, count(t, pool, "SELECT count(*) FROM audit_event WHERE org_id = $1", acme), "the other organization")
}
