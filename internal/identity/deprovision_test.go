package identity

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// depCall is one call of a DeprovisionDeps function.
type depCall struct {
	name      string
	tx        pgx.Tx
	org, user uuid.UUID
	reason    string
}

// fakeDeps records the calls of DeprovisionDeps; fail, when set, fails the
// dependency named so.
type fakeDeps struct {
	calls []depCall
	fail  string
}

func (f *fakeDeps) deps() DeprovisionDeps {
	call := func(name string, tx pgx.Tx, org, user uuid.UUID, reason string) error {
		f.calls = append(f.calls, depCall{name: name, tx: tx, org: org, user: user, reason: reason})
		if f.fail == name {
			return errors.New(name + " failed")
		}
		return nil
	}
	return DeprovisionDeps{
		RevokeAccess: func(_ context.Context, tx pgx.Tx, o, u uuid.UUID) error { return call("access", tx, o, u, "") },
		EndAgentRuns: func(_ context.Context, tx pgx.Tx, o, u uuid.UUID) error { return call("runs", tx, o, u, "") },
		TerminateSessions: func(_ context.Context, tx pgx.Tx, o, u uuid.UUID, r string) (int, int, error) {
			return 3, 1, call("terminate", tx, o, u, r)
		},
	}
}

// deprovStand is alice, the owner, and bob, a member with a cookie session,
// a CLI session and an MCP session of his agent in acme, and a cookie
// session in other, on a Service with fake deps.
type deprovStand struct {
	t          *testing.T
	svc        *Service
	pool       *pgxpool.Pool
	org, other uuid.UUID
	alice, bob uuid.UUID
	deps       *fakeDeps
	tx         pgx.Tx // the transaction of the last deprovision
}

func newDeprovStand(t *testing.T) *deprovStand {
	t.Helper()
	svc, pool, _ := newTestService(t)
	s := &deprovStand{t: t, svc: svc, pool: pool, org: seedOrg(t, pool, "acme"), other: seedOrg(t, pool, "other"), deps: &fakeDeps{}}
	s.alice = seedUser(t, pool, s.org, "alice", principal.RoleOwner)
	s.bob = seedUser(t, pool, s.org, "bob", principal.RoleMember)
	_, err := pool.Exec(context.Background(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.other, s.bob)
	require.NoError(t, err)
	_, err = pool.Exec(context.Background(), `INSERT INTO user_session (token_hash, user_id, org_id, expires_at)
		VALUES ('\x01', $1, $2, now() + interval '1 day'), ('\x02', $1, $3, now() + interval '1 day')`, s.bob, s.org, s.other)
	require.NoError(t, err)
	_, err = pool.Exec(context.Background(), `INSERT INTO cli_session (org_id, user_id, client_id, refresh_hash, expires_at, absolute_expires_at)
		VALUES ($1, $2, 'werbot-cli', '\x01', now() + interval '1 day', now() + interval '1 day')`, s.org, s.bob)
	require.NoError(t, err)
	dbtest.Fixture{OrgID: s.org}.MCPSession(t, pool, s.bob, dbtest.Agent(t, pool, s.org, s.bob, "claude"))
	svc.SetDeprovisionDeps(s.deps.deps())
	return s
}

// inTx runs fn in one transaction of acme.
func (s *deprovStand) inTx(fn func(tx pgx.Tx) error) error {
	return dbx.InOrg(context.Background(), s.pool, s.org, uuid.Nil, fn)
}

func (s *deprovStand) deprovision(user uuid.UUID, reason, source string) error {
	return s.inTx(func(tx pgx.Tx) error {
		s.tx = tx
		return s.svc.Deprovision(context.Background(), tx, s.org, user, reason, source)
	})
}

func (s *deprovStand) count(query string, args ...any) int {
	return countRows(s.t, s.pool, query, args...)
}

// state is bob's disabled reason ("" when enabled), cookie sessions in acme
// and in other, and CLI sessions of acme revoked with reason.
func (s *deprovStand) state(reason string) (disabled string, cookies, otherCookies, cliRevoked int) {
	s.t.Helper()
	require.NoError(s.t, s.pool.QueryRow(context.Background(),
		"SELECT coalesce(disabled_reason, '') FROM membership WHERE org_id = $1 AND user_id = $2", s.org, s.bob).Scan(&disabled))
	return disabled, s.count("SELECT count(*) FROM user_session WHERE org_id = $1 AND user_id = $2", s.org, s.bob),
		s.count("SELECT count(*) FROM user_session WHERE org_id = $1 AND user_id = $2", s.other, s.bob),
		s.count("SELECT count(*) FROM cli_session WHERE org_id = $1 AND user_id = $2 AND revoke_reason = $3", s.org, s.bob, reason)
}

func (s *deprovStand) events(action string) []map[string]any {
	s.t.Helper()
	rows, err := s.pool.Query(context.Background(), `SELECT data FROM audit_event WHERE action = $1 AND actor_kind = 'system'
		AND actor_user_id IS NULL AND target_type = 'user' AND org_id = $2 ORDER BY id`, action, s.org)
	require.NoError(s.t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[map[string]any])
	require.NoError(s.t, err)
	return out
}

// TestDeprovision: one transaction disables bob, ends his sessions of acme
// (cookie, CLI and the MCP session of his agent) but not those of other,
// calls every dependency once in that transaction and audits by the system.
func TestDeprovision(t *testing.T) {
	s := newDeprovStand(t)
	disabled, cookies, other, cli := s.state("deprovision")
	require.Equal(t, []any{"", 1, 1, 0}, []any{disabled, cookies, other, cli}, "positive control")

	require.NoError(t, s.deprovision(s.bob, ReasonSCIM, "scim:idp-1"))
	disabled, cookies, other, cli = s.state("deprovision")
	assert.Equal(t, []any{"scim", 0, 1, 2}, []any{disabled, cookies, other, cli})
	require.Len(t, s.deps.calls, 3)
	for i, name := range []string{"access", "runs", "terminate"} {
		c := s.deps.calls[i]
		assert.Equal(t, []any{name, s.org, s.bob}, []any{c.name, c.org, c.user})
		assert.True(t, c.tx == s.tx, "in the caller's transaction")
	}
	assert.Equal(t, "deprovision", s.deps.calls[2].reason)
	assert.Equal(t, []map[string]any{{"reason": "scim", "source": "scim:idp-1"}}, s.events("member.deprovision"))
}

// TestDeprovisionAtomic: a failing step rolls every step back.
func TestDeprovisionAtomic(t *testing.T) {
	for _, step := range []string{"access", "terminate"} {
		t.Run(step, func(t *testing.T) {
			s := newDeprovStand(t)
			s.deps.fail = step
			require.ErrorContains(t, s.deprovision(s.bob, ReasonSCIM, "scim:idp-1"), step+" failed")
			disabled, cookies, _, cli := s.state("deprovision")
			assert.Equal(t, []any{"", 1, 0}, []any{disabled, cookies, cli})
			assert.Empty(t, s.events("member.deprovision"))
		})
	}
}

// TestDeprovisionIdempotent: a disabled member is asked for what is left, and as nothing is,
// not a row of acme or of other changes. TestDeprovisionTwice (internal/app) has the same
// with the real services.
func TestDeprovisionIdempotent(t *testing.T) {
	s := newDeprovStand(t)
	require.NoError(t, s.deprovision(s.bob, ReasonSCIM, "scim:idp-1"))
	require.Len(t, s.deps.calls, 3, "positive control")
	b := busyStand{sys: dbtest.SystemPool(t, s.pool)}
	before := [2]string{b.rows(t, s.org), b.rows(t, s.other)}
	require.NoError(t, s.deprovision(s.bob, ReasonSSF, "ssf:stream-1"))
	assert.Len(t, s.deps.calls, 6, "every dependency looks for something left")
	assert.Equal(t, before, [2]string{b.rows(t, s.org), b.rows(t, s.other)})
	assert.Len(t, s.events("member.deprovision"), 1)
	disabled, _, _, _ := s.state("deprovision")
	assert.Equal(t, "scim", disabled, "the first reason stays")
}

// TestDeprovisionLastOwner: the last enabled owner is never disabled; a
// disabled owner does not count as the remaining one.
func TestDeprovisionLastOwner(t *testing.T) {
	s := newDeprovStand(t)
	err := s.deprovision(s.alice, ReasonSCIM, "scim:idp-1")
	require.ErrorIs(t, err, ErrLastOwner)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.EqualError(t, err, "last owner cannot be disabled: failed precondition")
	assert.Zero(t, s.count("SELECT count(*) FROM membership WHERE disabled_at IS NOT NULL"))
	assert.Empty(t, s.deps.calls)

	carol := seedUser(t, s.pool, s.org, "carol", principal.RoleOwner)
	require.NoError(t, s.deprovision(s.alice, ReasonSCIM, "scim:idp-1"), "a second enabled owner remains")
	require.ErrorIs(t, s.deprovision(carol, ReasonSCIM, "scim:idp-1"), ErrLastOwner, "the disabled alice does not count")
}

// TestDeprovisionLastOwnerKeepsTx: the refusal writes nothing and leaves the
// caller's transaction usable.
func TestDeprovisionLastOwnerKeepsTx(t *testing.T) {
	s := newDeprovStand(t)
	ctx := context.Background()
	require.NoError(t, s.inTx(func(tx pgx.Tx) error {
		require.ErrorIs(t, s.svc.Deprovision(ctx, tx, s.org, s.alice, ReasonSCIM, "scim:idp-1"), ErrLastOwner)
		return s.svc.Deprovision(ctx, tx, s.org, s.bob, ReasonSCIM, "scim:idp-1")
	}))
	disabled, _, _, _ := s.state("deprovision")
	assert.Equal(t, "scim", disabled)
}

// TestLastEnabledOwner: role changes, removals and account deletion count
// enabled owners only.
func TestLastEnabledOwner(t *testing.T) {
	s := newDeprovStand(t)
	carol := seedUser(t, s.pool, s.org, "carol", principal.RoleOwner)
	ctx, _ := loginCtx(t, s.svc, "alice")
	check := func() error {
		return s.inTx(func(tx pgx.Tx) error { return ensureNotLastOwner(ctx, newStore(tx), s.org, s.alice) })
	}
	require.NoError(t, check(), "positive control: carol counts while enabled")
	require.NoError(t, s.svc.RequestAccountDeletion(ctx), "positive control: alice is not the sole owner")

	_, err := s.pool.Exec(ctx, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", carol)
	require.NoError(t, err)
	require.ErrorIs(t, check(), apperr.ErrFailedPrecondition)
	require.ErrorIs(t, s.svc.UpdateMemberRole(ctx, s.alice, principal.RoleAdmin), apperr.ErrFailedPrecondition)
	require.ErrorIs(t, s.svc.RemoveMember(ctx, s.alice), apperr.ErrFailedPrecondition)
	require.ErrorIs(t, s.svc.RequestAccountDeletion(ctx), apperr.ErrFailedPrecondition)
	assert.Equal(t, principal.RoleOwner, roleOf(t, s.pool, s.org, s.alice))
}

// TestDeprovisionValidates: bad input, an unknown member and unwired
// dependencies fail before any write.
func TestDeprovisionValidates(t *testing.T) {
	s := newDeprovStand(t)
	carol := seedUser(t, s.pool, s.org, "carol", principal.RoleMember)
	require.NoError(t, s.deprovision(carol, ReasonIdP, "recheck:ldap:x"), "positive control")
	for name, c := range map[string]struct{ reason, source string }{
		"reason": {"bogus", "scim:x"}, "empty source": {ReasonSCIM, ""}, "long source": {ReasonSCIM, strings.Repeat("s", 129)},
	} {
		require.ErrorIs(t, s.deprovision(s.bob, c.reason, c.source), apperr.ErrInvalidArgument, name)
	}
	require.ErrorIs(t, s.deprovision(uuid.New(), ReasonSCIM, "scim:x"), apperr.ErrNotFound)
	s.svc.SetDeprovisionDeps(DeprovisionDeps{RevokeAccess: s.deps.deps().RevokeAccess})
	require.EqualError(t, s.deprovision(s.bob, ReasonSCIM, "scim:x"), "identity: deprovision dependencies not set")
	disabled, _, _, _ := s.state("deprovision")
	assert.Empty(t, disabled)
}

// TestReactivate: reactivation enables the membership only (role, teams
// kept; no session opened); an enabled member is left as is.
func TestReactivate(t *testing.T) {
	s := newDeprovStand(t)
	team := seedTeam(t, s.pool, s.org, "ops", s.bob)
	require.NoError(t, s.deprovision(s.bob, ReasonSCIM, "scim:idp-1"))
	reactivate := func(user uuid.UUID, source string) error {
		return s.inTx(func(tx pgx.Tx) error { return s.svc.Reactivate(context.Background(), tx, s.org, user, source) })
	}

	require.NoError(t, reactivate(s.bob, "scim:idp-1"))
	disabled, cookies, _, _ := s.state("deprovision")
	assert.Equal(t, []any{"", 0}, []any{disabled, cookies}, "enabled, no session restored")
	assert.Zero(t, s.count("SELECT count(*) FROM membership WHERE user_id = $1 AND disabled_at IS NOT NULL", s.bob))
	assert.Equal(t, principal.RoleMember, roleOf(t, s.pool, s.org, s.bob))
	teams, err := s.svc.UserTeams(context.Background(), s.org, s.bob)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{team}, teams)
	assert.Equal(t, []map[string]any{{"source": "scim:idp-1"}}, s.events("member.reactivate"))

	require.NoError(t, reactivate(s.bob, "scim:idp-1"), "enabled: nothing to do")
	assert.Len(t, s.events("member.reactivate"), 1)
	require.ErrorIs(t, reactivate(uuid.New(), "scim:idp-1"), apperr.ErrNotFound)
	require.ErrorIs(t, reactivate(s.bob, ""), apperr.ErrInvalidArgument)
}

// TestRevokeSessions: sessions end and the live ones are asked to
// terminate; membership, grants and runs stay.
func TestRevokeSessions(t *testing.T) {
	s := newDeprovStand(t)
	revoke := func(user uuid.UUID) error {
		return s.inTx(func(tx pgx.Tx) error { return s.svc.RevokeSessions(context.Background(), tx, s.org, user, ReasonIdP) })
	}
	require.NoError(t, revoke(s.bob))
	disabled, cookies, other, cli := s.state("idp")
	assert.Equal(t, []any{"", 0, 1, 2}, []any{disabled, cookies, other, cli})
	require.Len(t, s.deps.calls, 1, "neither access nor runs")
	assert.Equal(t, depCall{name: "terminate", tx: s.deps.calls[0].tx, org: s.org, user: s.bob, reason: "idp"}, s.deps.calls[0])
	assert.Equal(t, []map[string]any{{"reason": "idp", "sessions": 3.0, "gateway_away": 1.0}}, s.events("member.sessions.revoke"))
	require.ErrorIs(t, revoke(uuid.New()), apperr.ErrNotFound)
}
