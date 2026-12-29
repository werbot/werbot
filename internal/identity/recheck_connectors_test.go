package identity

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// fakeConnector is a connector whose StaleLinks claims links in order (a
// claimed link is not handed out again) and whose Recheck answers recheck, or
// recheckOf for the subject.
type fakeConnector struct {
	sdk.AuthConnector // the calls a recheck makes are overridden
	kind              string
	links             []sdk.ExternalLink
	staleErr          error
	recheck           func(ctx context.Context) (sdk.RecheckResult, error)
	recheckOf         func(ctx context.Context, subject string) (sdk.RecheckResult, error)
	mu                sync.Mutex // of asked, and of links when several are given back
	asked             []string
	link              sdk.ExternalLink // what releasingConnector gives back
}

func (c *fakeConnector) Kind() string { return c.kind }

func (c *fakeConnector) StaleLinks(_ context.Context, _ time.Duration, limit int) ([]sdk.ExternalLink, error) {
	n := min(limit, len(c.links))
	out := c.links[:n]
	c.links = c.links[n:]
	return out, c.staleErr
}

func (c *fakeConnector) Recheck(ctx context.Context, _ uuid.UUID, subject string) (sdk.RecheckResult, error) {
	c.mu.Lock()
	c.asked = append(c.asked, subject)
	c.mu.Unlock()
	if c.recheckOf != nil {
		return c.recheckOf(ctx, subject)
	}
	return c.recheck(ctx)
}

// answer is a Recheck that answers r.
func answer(r sdk.RecheckResult, err error) func(context.Context) (sdk.RecheckResult, error) {
	return func(context.Context) (sdk.RecheckResult, error) { return r, err }
}

// recheckStand is bob, a member with a cookie and a CLI session, linked to
// sub-bob of the ldap connector conn.
type recheckStand struct {
	t    *testing.T
	svc  *Service
	pool *pgxpool.Pool
	org  uuid.UUID
	bob  uuid.UUID
	ref  IdPRef
	conn *fakeConnector
}

func newRecheckStand(t *testing.T, recheck func(context.Context) (sdk.RecheckResult, error)) *recheckStand {
	t.Helper()
	svc, pool, _ := newTestService(t)
	s := &recheckStand{t: t, svc: svc, pool: pool, org: seedOrg(t, pool, "acme")}
	s.bob = seedUser(t, pool, s.org, "bob", principal.RoleMember)
	loginCtx(t, svc, "bob")
	_, err := pool.Exec(context.Background(), `INSERT INTO cli_session (org_id, user_id, client_id, refresh_hash, expires_at, absolute_expires_at)
		VALUES ($1, $2, 'werbot-cli', '\x01', now() + interval '1 day', now() + interval '1 day')`, s.org, s.bob)
	require.NoError(t, err)
	s.ref = IdPRef{OrgID: s.org, IdPID: uuid.New()} // the kind is the connector's
	s.conn = &fakeConnector{kind: "ldap", recheck: recheck}
	require.NoError(t, svc.cfg.Connectors.Add(s.conn))
	svc.SetDeprovisionDeps((&fakeDeps{}).deps())
	s.stale()
	return s
}

// stale hands bob's link out on the next StaleLinks (the next window).
func (s *recheckStand) stale() {
	s.conn.links = append(s.conn.links, sdk.ExternalLink{Ref: s.ref, UserID: s.bob, Subject: "sub-bob"})
}

func (s *recheckStand) run() error {
	return s.svc.RecheckConnectors(context.Background(), 50*time.Minute, 100)
}

// sessions counts bob's cookie sessions and reads his CLI session's revoke reason.
func (s *recheckStand) sessions() (cookies int, cliReason string) {
	s.t.Helper()
	require.NoError(s.t, s.pool.QueryRow(context.Background(),
		"SELECT coalesce(revoke_reason, '') FROM cli_session WHERE user_id = $1", s.bob).Scan(&cliReason))
	return sessionsOf(s.t, s.pool, s.bob), cliReason
}

// audits returns the data of the events action by the system on user target, oldest first.
func (s *recheckStand) audits(action string, target uuid.UUID) []map[string]any {
	s.t.Helper()
	rows, err := s.pool.Query(context.Background(), `SELECT data FROM audit_event
		WHERE action = $1 AND org_id = $2 AND actor_kind = 'system' AND target_type = 'user' AND target_id = $3 ORDER BY id`,
		action, s.org, target.String())
	require.NoError(s.t, err)
	var out []map[string]any
	for rows.Next() {
		var d map[string]any
		require.NoError(s.t, rows.Scan(&d))
		out = append(out, d)
	}
	require.NoError(s.t, rows.Err())
	return out
}

// soleOwner makes bob the only owner of acme: Deprovision refuses him, so
// an inactive answer only ends his sessions.
func (s *recheckStand) soleOwner() {
	s.t.Helper()
	_, err := s.pool.Exec(context.Background(), "UPDATE membership SET role = 'owner' WHERE user_id = $1", s.bob)
	require.NoError(s.t, err)
}

func (s *recheckStand) disabledReason() string {
	s.t.Helper()
	var reason string
	require.NoError(s.t, s.pool.QueryRow(context.Background(),
		"SELECT coalesce(disabled_reason, '') FROM membership WHERE org_id = $1 AND user_id = $2", s.org, s.bob).Scan(&reason))
	return reason
}

// TestRecheckInactiveDeprovisions: an inactive answer deprovisions the user;
// the last enabled owner keeps the membership and loses the sessions only.
func TestRecheckInactiveDeprovisions(t *testing.T) {
	s := newRecheckStand(t, answer(sdk.RecheckResult{Active: false}, nil))
	seedUser(t, s.pool, s.org, "eve", principal.RoleMember)
	_, eveToken := loginCtx(t, s.svc, "eve")
	cookies, reason := s.sessions()
	require.Equal(t, 1, cookies, "control: bob has a session")
	require.Empty(t, reason)
	require.Empty(t, s.disabledReason())

	require.NoError(t, s.run())
	cookies, reason = s.sessions()
	assert.Zero(t, cookies, "cookie sessions deleted")
	assert.Equal(t, "deprovision", reason)
	assert.Equal(t, "idp", s.disabledReason())
	assert.Equal(t, []map[string]any{{"reason": "idp", "source": "recheck:ldap:" + s.ref.IdPID.String()}},
		s.audits("member.deprovision", s.bob))
	assert.Empty(t, s.audits("idp.recheck.revoke", s.bob))
	_, err := s.svc.AuthenticateSession(context.Background(), eveToken)
	assert.NoError(t, err, "other users keep their sessions")

	owner := newRecheckStand(t, answer(sdk.RecheckResult{Active: false}, nil))
	owner.soleOwner()
	require.NoError(t, owner.run())
	cookies, reason = owner.sessions()
	assert.Equal(t, []any{0, "idp", ""}, []any{cookies, reason, owner.disabledReason()}, "the last owner stays enabled")
	assert.Equal(t, []map[string]any{{"idp_id": owner.ref.IdPID.String(), "subject": "sub-bob", "kind": "ldap"}},
		owner.audits("idp.recheck.revoke", owner.bob))
	assert.Empty(t, owner.audits("member.deprovision", owner.bob))

	gone := newRecheckStand(t, answer(sdk.RecheckResult{Active: false}, nil))
	_, err = gone.pool.Exec(context.Background(), "DELETE FROM membership WHERE user_id = $1", gone.bob)
	require.NoError(t, err)
	assert.NoError(t, gone.run(), "a membership gone after StaleLinks: nothing to revoke")
}

func TestRecheckConnectorsRevokeCLIOnly(t *testing.T) {
	s := newRecheckStand(t, answer(sdk.RecheckResult{Active: false}, nil))
	s.soleOwner()
	_, err := s.pool.Exec(context.Background(), "DELETE FROM user_session WHERE user_id = $1", s.bob)
	require.NoError(t, err)

	require.NoError(t, s.run())
	_, reason := s.sessions()
	assert.Equal(t, "idp", reason)
	assert.Len(t, s.audits("idp.recheck.revoke", s.bob), 1, "a revoked CLI session alone is audited")
}

func TestRecheckConnectorsRevokeAuditOnce(t *testing.T) {
	s := newRecheckStand(t, answer(sdk.RecheckResult{Active: false}, nil))
	s.soleOwner()
	require.NoError(t, s.run())
	require.Len(t, s.audits("idp.recheck.revoke", s.bob), 1, "control: the revocation is audited")

	s.stale()
	require.NoError(t, s.run())
	assert.Equal(t, []string{"sub-bob", "sub-bob"}, s.conn.asked, "asked again in the next window")
	assert.Len(t, s.audits("idp.recheck.revoke", s.bob), 1, "no session left: no new event")
}

func TestRecheckConnectorsErrorKeeps(t *testing.T) {
	cases := map[string]func(*recheckStand){
		"error": func(s *recheckStand) {
			s.conn.recheck = answer(sdk.RecheckResult{}, errors.New("directory unavailable"))
		},
		"not supported": func(s *recheckStand) { s.conn.recheck = answer(sdk.RecheckResult{}, sdk.ErrNotSupported) },
		"timeout": func(s *recheckStand) {
			s.conn.recheck = func(ctx context.Context) (sdk.RecheckResult, error) {
				<-ctx.Done()
				return sdk.RecheckResult{}, ctx.Err()
			}
		},
	}
	for name, fail := range cases {
		t.Run(name, func(t *testing.T) {
			s := newRecheckStand(t, nil)
			s.soleOwner()
			support := dbtest.SupportBy(t, s.pool, s.bob)
			fail(s)
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				assert.NoError(t, s.run(), "a connector answer is never a job error")
				if name == "timeout" {
					assert.Equal(t, 10*time.Second, time.Since(start), "one link waits 10 s")
				}
			})
			cookies, reason := s.sessions()
			assert.Equal(t, 1, cookies, "cookie session alive")
			assert.Empty(t, reason, "CLI session alive")
			assert.Empty(t, s.audits("idp.recheck.revoke", s.bob))
			assert.Empty(t, s.audits("idp.recheck.sync", s.bob))
			assert.Empty(t, s.disabledReason(), "membership enabled")
			assert.Equal(t, "open", dbtest.SupportState(t, s.pool, support))

			s.conn.recheck = answer(sdk.RecheckResult{Active: false}, nil)
			s.stale()
			require.NoError(t, s.run())
			cookies, _ = s.sessions()
			assert.Zero(t, cookies, "control: the same link is revoked once the connector says inactive")
			assert.Equal(t, "requester_signed_out", dbtest.SupportState(t, s.pool, support), "control")
		})
	}
}

func TestRecheckConnectorsSyncsGroups(t *testing.T) {
	s := newRecheckStand(t, answer(sdk.RecheckResult{Active: true, Groups: []string{"dev", "admins"}}, nil))
	ops, dev := seedTeam(t, s.pool, s.org, "ops", s.bob), seedTeam(t, s.pool, s.org, "dev")
	other := seedTeam(t, s.pool, s.org, "other", s.bob)
	owner := seedUser(t, s.pool, s.org, "olga", principal.RoleOwner)
	s.ref.Mapping = []ClaimMapping{{Claim: "groups", Regex: "ops", TeamID: &ops}, {Claim: "groups", Regex: "dev", TeamID: &dev},
		{Claim: "groups", Regex: "admins", Role: principal.RoleAdmin}}
	s.conn.links = []sdk.ExternalLink{{Ref: s.ref, UserID: s.bob, Subject: "sub-bob"}, {Ref: s.ref, UserID: owner, Subject: "sub-olga"}}

	support := dbtest.SupportBy(t, s.pool, s.bob)
	require.NoError(t, s.run())
	assert.Equal(t, "open", dbtest.SupportState(t, s.pool, support), "an active user keeps the access")
	teams, err := s.svc.UserTeams(context.Background(), s.org, s.bob)
	require.NoError(t, err)
	assert.ElementsMatch(t, []uuid.UUID{dev, other}, teams, "ops left, dev joined, the unmapped team kept")
	assert.Equal(t, principal.RoleAdmin, roleOf(t, s.pool, s.org, s.bob))
	assert.Equal(t, principal.RoleOwner, roleOf(t, s.pool, s.org, owner), "an owner keeps the role")
	assert.Equal(t, []map[string]any{{"idp_id": s.ref.IdPID.String(), "kind": "ldap", "teams_added": []any{dev.String()},
		"teams_removed": []any{ops.String()}, "role": principal.RoleAdmin}}, s.audits("idp.recheck.sync", s.bob))
	assert.Len(t, s.audits("idp.recheck.sync", owner), 1, "the owner joins the mapped team")
	cookies, _ := s.sessions()
	assert.Equal(t, 1, cookies, "an active user keeps the session")
	assert.Empty(t, s.disabledReason(), "an active user stays enabled")

	s.stale()
	require.NoError(t, s.run())
	assert.Len(t, s.audits("idp.recheck.sync", s.bob), 1, "nothing changed: no new event")
}

func roleOf(t *testing.T, pool *pgxpool.Pool, orgID, userID uuid.UUID) string {
	t.Helper()
	var role string
	require.NoError(t, pool.QueryRow(context.Background(),
		"SELECT role FROM membership WHERE org_id = $1 AND user_id = $2", orgID, userID).Scan(&role))
	return role
}
