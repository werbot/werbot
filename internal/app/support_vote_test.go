package app

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// held runs first, which waits for table once it has its first locks, then second, which
// waits too, lets them go and returns their errors. It fails when second does not wait.
func (s supportServices) held(t *testing.T, table string, first, second func() error) (errs [2]error) {
	t.Helper()
	gate, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer gate.Rollback(context.Background()) //nolint:errcheck // done on success
	_, err = gate.Exec(t.Context(), "LOCK TABLE "+pgx.Identifier{table}.Sanitize()+" IN EXCLUSIVE MODE")
	require.NoError(t, err)
	login, done := dbtest.LoginPool(t, s.pool), [2]chan error{make(chan error, 1), make(chan error, 1)}
	for i, op := range []func() error{first, second} {
		go func() { done[i] <- op() }()
		require.Eventually(t, func() bool {
			var n int
			err := login.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&n)
			return err == nil && n == i+1
		}, 10*time.Second, 5*time.Millisecond, "operation %d waits", i+1)
	}
	require.NoError(t, gate.Rollback(t.Context()))
	return [2]error{<-done[0], <-done[1]}
}

// TestSupportVoteMeetsEnd: the customer decides a request of support for a resource while
// the access of that person ends. Whichever comes second waits; neither fails with a
// deadlock. The access is over in both orders, with the request and its grant, and a
// vote that comes too late finds no request.
func TestSupportVoteMeetsEnd(t *testing.T) {
	ctx := context.Background()
	ask := func(t *testing.T) (s supportServices, id uuid.UUID, revoke func() error) {
		t.Helper()
		s = newSupportServices(t)
		s.f.ApprovalPolicy(t, s.pool, "manual", access.ModeManual, `{"resource_ids": ["`+s.f.ResourceID.String()+`"]}`, `{"all_users": true}`, `{}`)
		p := s.f.Principal(s.staff)
		p.Role, p.SupportRequestID = principal.RoleAdmin, &s.request
		a, err := s.d.Access.CreateRequest(ctx, p, access.CreateRequestInput{ResourceID: &s.f.ResourceID, Reason: "x"})
		require.NoError(t, err)
		return s, a.ID, func() error { _, err := s.d.Support.Revoke(ctx, s.f.Principal(s.f.OwnerID), s.request); return err }
	}
	left := func(t *testing.T, s supportServices) (n int) {
		t.Helper()
		require.NoError(t, s.sys.QueryRow(ctx, `SELECT (SELECT count(*) FROM membership WHERE user_id = $1) + (SELECT count(*) FROM approval WHERE requester_user_id = $1)
			+ (SELECT count(*) FROM access_grant WHERE user_id = $1)`, s.staff).Scan(&n))
		return n
	}
	for name, vote := range map[string]struct {
		do   func(s supportServices, id uuid.UUID) error
		late error
	}{
		"approve": {func(s supportServices, id uuid.UUID) error {
			_, err := s.d.Access.Decide(ctx, s.f.Principal(s.f.OwnerID), id, true, "")
			return err
		}, apperr.ErrNotFound},
		"deny": {func(s supportServices, id uuid.UUID) error {
			_, err := s.d.Access.Decide(ctx, s.f.Principal(s.f.OwnerID), id, false, "")
			return err
		}, apperr.ErrNotFound},
		"module": {func(s supportServices, id uuid.UUID) error {
			return dbx.InOrg(ctx, s.pool, s.f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
				return s.d.Access.Approvals().AddVote(ctx, tx, id, sdk.Vote{UserID: s.f.OwnerID, Decision: sdk.VoteApprove, Via: sdk.ViaOnCall, GrantUntil: time.Now().Add(time.Hour)})
			})
		}, sdk.ErrNotEligible},
	} {
		t.Run("the end before "+name, func(t *testing.T) {
			s, id, revoke := ask(t)
			errs := s.held(t, "user_session", revoke, func() error { return vote.do(s, id) })
			require.NoError(t, errs[0])
			require.ErrorIs(t, errs[1], vote.late)
			assert.Zero(t, left(t, s))
		})
		if name == "module" { // never votes on a request of support
			continue
		}
		t.Run(name+" before the end", func(t *testing.T) {
			s, id, revoke := ask(t)
			errs := s.held(t, "approval_vote", func() error { return vote.do(s, id) }, revoke)
			require.NoError(t, errs[0])
			require.NoError(t, errs[1])
			assert.Zero(t, left(t, s))
			var decided int
			require.NoError(t, s.sys.QueryRow(ctx, "SELECT count(*) FROM audit_event WHERE target_id = $1::text AND action = 'access.request.' || $2", id, name).Scan(&decided))
			assert.Equal(t, 1, decided, "control: it was decided")
		})
	}
}
