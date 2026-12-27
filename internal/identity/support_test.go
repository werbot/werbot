package identity

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// supportStand is staff, an instance admin with a second factor (secret) who is a
// regular member of home, and customer, whose owner is olga and where the request of
// staff waits. deps records what the end of an access calls.
type supportStand struct {
	cliStand
	home, customer, staff, olga, request uuid.UUID
	secret                               string
	deps                                 *fakeDeps
}

const staffEmail = "staff@example.com"

func newSupportStand(t *testing.T) supportStand {
	t.Helper()
	s := supportStand{cliStand: newCLIStand(t), deps: &fakeDeps{}}
	s.home, s.customer = seedOrg(t, s.pool, "Home"), seedOrg(t, s.pool, "Customer")
	s.olga = seedUser(t, s.pool, s.customer, "olga", principal.RoleOwner)
	s.staff, s.request = dbtest.NewSupport(t, s.pool, dbtest.Tenant{ID: s.customer, Name: "Customer"})
	s.exec(t, "UPDATE users SET email = $2, login = 'staff', password_hash = $3, email_verified_at = now() WHERE id = $1",
		s.staff, staffEmail, testPasswordHash())
	s.exec(t, "DELETE FROM totp_secret WHERE user_id = $1", s.staff)
	s.secret = dbtest.Fixture{}.TOTP(t, s.pool, s.svc.cfg.Box, s.staff)
	join(t, s.pool, s.home, s.staff, principal.RoleMember)
	s.svc.SetDeprovisionDeps(s.deps.deps())
	return s
}

func (s supportStand) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := s.pool.Exec(context.Background(), query, args...)
	require.NoError(t, err)
}

// grant starts the access of request for an hour, as an approval does.
func (s supportStand) grant(t *testing.T, request uuid.UUID) {
	t.Helper()
	s.exec(t, "UPDATE support_access_request SET status = 'active', started_at = now(), expires_at = now() + interval '1 hour' WHERE id = $1", request)
	require.NoError(t, s.add(principal.RoleAdmin, request))
}

func (s supportStand) add(role string, request uuid.UUID) error {
	return dbx.System(context.Background(), s.svc.pool, dbx.ReasonSupport, func(tx pgx.Tx) error {
		return s.svc.AddSupportMember(context.Background(), tx, s.customer, s.staff, role, time.Now().Add(time.Hour), request)
	})
}

// expire lets the access run out; nothing has removed the membership yet.
func (s supportStand) expire(t *testing.T) {
	t.Helper()
	s.exec(t, "UPDATE membership SET expires_at = now() - interval '1 second' WHERE org_id = $1 AND user_id = $2", s.customer, s.staff)
}

// turnBack undoes expire: a real access never gets longer, the clock of a test does.
func (s supportStand) turnBack(t *testing.T) {
	t.Helper()
	_, err := dbtest.OwnerPool(t, s.pool).Exec(context.Background(), "ALTER TABLE membership DISABLE TRIGGER membership_support_fixed")
	require.NoError(t, err)
	s.exec(t, "UPDATE membership SET expires_at = now() + interval '1 hour' WHERE org_id = $1 AND user_id = $2", s.customer, s.staff)
}

// endIn removes the membership of request in tx and closes the request.
func (s supportStand) endIn(ctx context.Context, tx pgx.Tx, request uuid.UUID) error {
	if err := s.svc.RemoveSupportMember(ctx, tx, s.customer, s.staff, request); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "UPDATE support_access_request SET status = 'ended', expires_at = now() WHERE id = $1 AND status = 'active'", request)
	return err
}

func (s supportStand) end(request uuid.UUID) error {
	return dbx.System(context.Background(), s.svc.pool, dbx.ReasonSupport, func(tx pgx.Tx) error {
		return s.endIn(context.Background(), tx, request)
	})
}

// again is a new request of staff in the customer's organization.
func (s supportStand) again(t *testing.T) (request uuid.UUID) {
	t.Helper()
	require.NoError(t, s.pool.QueryRow(context.Background(), `INSERT INTO support_access_request
		(org_id, requested_by, requester_name, requester_email, reason, role, duration, expires_at)
		VALUES ($1, $2, 'Staff', $3, 'It does not start again', 'admin', '1 hour', now() + interval '12 hours') RETURNING id`,
		s.customer, s.staff, staffEmail).Scan(&request))
	return request
}

// members counts the memberships of staff in the customer's organization.
func (s supportStand) members(t *testing.T) int {
	t.Helper()
	return count(t, s.pool, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2", s.customer, s.staff)
}

// TestAddSupportMember: the row has the role, the end and the request, and the
// gateways hear of it. No other role and no member, also not a second time.
func TestAddSupportMember(t *testing.T) {
	s := newSupportStand(t)
	before := count(t, s.pool, "SELECT count(*) FROM membership")
	for _, role := range []string{principal.RoleOwner, "", "root"} {
		require.ErrorIs(t, s.add(role, s.request), apperr.ErrInvalidArgument, role)
	}
	conn, err := dbtest.LoginPool(t, s.svc.pool).Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(t.Context(), "LISTEN werbot_org_changed")
	require.NoError(t, err)

	require.ErrorContains(t, s.add(principal.RoleAdmin, s.request), "23503", "the commit refuses a request that waits")
	s.exec(t, "UPDATE support_access_request SET status = 'active', started_at = now() WHERE id = $1", s.request)
	require.ErrorContains(t, s.add(principal.RoleMember, s.request), "23503", "and another role than was asked for")
	require.Equal(t, before, count(t, s.pool, "SELECT count(*) FROM membership"))

	require.NoError(t, s.add(principal.RoleAdmin, s.request))
	assert.Equal(t, 1, count(t, s.pool, `SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2 AND role = 'admin' AND support_request_id = $3
		AND expires_at BETWEEN now() + interval '59 minutes' AND now() + interval '61 minutes' AND sessions_revoked_at IS NOT NULL`, s.customer, s.staff, s.request))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	n, err := conn.Conn().WaitForNotification(ctx)
	require.NoError(t, err)
	assert.Equal(t, s.customer.String(), n.Payload)

	err = s.add(principal.RoleMember, s.request)
	require.ErrorIs(t, err, ErrAlreadyMember)
	assert.EqualError(t, err, "already a member of the organization: failed precondition")
	assert.Equal(t, before+1, count(t, s.pool, "SELECT count(*) FROM membership"))

	s.exec(t, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", s.customer, s.staff)
	join(t, s.pool, s.customer, s.staff, principal.RoleMember)
	require.ErrorIs(t, s.add(principal.RoleAdmin, s.request), ErrAlreadyMember, "a regular member")
	assert.Equal(t, principal.RoleMember, memberRole(t, s.pool, s.customer, s.staff))
}

// TestRemoveSupportMember: the end takes with it all that the access gave in the
// customer's organization and asks the gateways to end the sessions while the rows
// they need are there. The regular membership of the person, the members of the
// customer and a membership of another request stay.
func TestRemoveSupportMember(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	fill := func(org, user uuid.UUID) {
		f := dbtest.Fixture{OrgID: org}
		sessionIn(t, s.svc, s.pool, user, org)
		s.cliLogin(t, org, user)
		dbtest.Team(t, s.pool, org, user)
		res := dbtest.Resource(t, s.pool, org, uuid.NewString(), nil)
		f.Grant(t, s.pool, user, res, time.Hour)
		s.exec(t, "INSERT INTO access_binding (org_id, subject_type, subject_id, resource_id, created_by) VALUES ($1, 'user', $2, $3, $2)", org, user, res)
		dbtest.AgentRun(t, s.pool, org, dbtest.Agent(t, s.pool, org, user, "claude"), 10, 1)
		for _, kind := range []string{tokenMFALogin, tokenEmailChange} {
			s.exec(t, `INSERT INTO one_time_token (token_hash, kind, org_id, user_id, email, expires_at)
				VALUES ($1, $2, $3, $4, 'x@example.com', now() + interval '1 hour')`, []byte(uuid.NewString()), kind, org, user)
		}
	}
	left := func(org, user uuid.UUID) (out []int) {
		for _, table := range []string{"membership WHERE org_id = $1 AND user_id", "user_session WHERE org_id = $1 AND user_id",
			"cli_session WHERE org_id = $1 AND user_id", "team_member WHERE org_id = $1 AND user_id", "access_grant WHERE org_id = $1 AND user_id",
			"access_binding WHERE org_id = $1 AND subject_id", "agent WHERE org_id = $1 AND sponsor_user_id", "agent_run WHERE org_id = $1 AND sponsor_user_id",
			"one_time_token WHERE used_at IS NULL AND org_id = $1 AND user_id"} {
			out = append(out, count(t, s.pool, "SELECT count(*) FROM "+table+" = $2", org, user))
		}
		return out
	}
	fill(s.customer, s.staff)
	fill(s.customer, s.olga)
	fill(s.home, s.staff)
	all, none := []int{1, 1, 1, 1, 1, 1, 1, 1, 2}, make([]int, 9)
	require.Equal(t, all, left(s.customer, s.staff), "control")

	require.NoError(t, s.end(uuid.New()), "another request")
	assert.Empty(t, s.deps.calls)
	require.Equal(t, all, left(s.customer, s.staff))

	s.deps.fail = "terminate"
	require.ErrorContains(t, s.end(s.request), "terminate failed")
	require.Equal(t, all, left(s.customer, s.staff), "an end that fails changes nothing")
	s.deps.fail, s.deps.calls = "", nil

	var seen int // the agent runs while the sessions are asked to end
	deps := s.deps.deps()
	terminate := deps.TerminateSessions
	deps.TerminateSessions = func(ctx context.Context, tx pgx.Tx, o, u uuid.UUID, reason string) (int, int, error) {
		require.NoError(t, tx.QueryRow(ctx, "SELECT count(*) FROM agent_run WHERE org_id = $1 AND sponsor_user_id = $2", o, u).Scan(&seen))
		// What the session service does: the second change of the row in tx.
		if _, err := tx.Exec(ctx, "UPDATE membership SET sessions_revoked_at = clock_timestamp() WHERE org_id = $1 AND user_id = $2", o, u); err != nil {
			return 0, 0, err
		}
		return terminate(ctx, tx, o, u, reason)
	}
	s.svc.SetDeprovisionDeps(deps)
	require.NoError(t, s.end(s.request))
	require.Len(t, s.deps.calls, 1)
	call := s.deps.calls[0]
	assert.Equal(t, []any{"terminate", s.customer, s.staff, "support_access"}, []any{call.name, call.org, call.user, call.reason})
	assert.Equal(t, 1, seen, "asked before the membership goes")
	assert.Equal(t, none, left(s.customer, s.staff))
	assert.Equal(t, all, left(s.home, s.staff))
	assert.Equal(t, all, left(s.customer, s.olga))

	require.NoError(t, s.end(s.request), "a second time")
	assert.Len(t, s.deps.calls, 1)

	s.svc.SetDeprovisionDeps(DeprovisionDeps{})
	require.ErrorIs(t, s.end(s.request), errDepsNotSet)
}

// TestRemoveSupportMemberRegular: the request of an ended access does not take away
// the regular membership the person got later.
func TestRemoveSupportMemberRegular(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	require.NoError(t, s.end(s.request))
	require.Zero(t, s.members(t), "control")
	join(t, s.pool, s.customer, s.staff, principal.RoleMember)
	require.NoError(t, s.end(s.request))
	assert.Equal(t, 1, s.members(t))
}
