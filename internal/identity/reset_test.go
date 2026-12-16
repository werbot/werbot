package identity

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

const resetURLPrefix = "https://werbot.test/reset-password/"

// requestReset seeds alice, requests a reset for her and returns the emailed token.
func requestReset(t *testing.T, svc *Service, q *dbtest.Mails) string {
	t.Helper()
	require.NoError(t, svc.RequestPasswordReset(context.Background(), "Alice@Example.com"))
	require.Len(t, q.Sent(), 1)
	url := q.Sent()[0].Data["url"]
	require.True(t, strings.HasPrefix(url, resetURLPrefix))
	return strings.TrimPrefix(url, resetURLPrefix)
}

func TestRequestPasswordResetDoesNotRevealAccount(t *testing.T) {
	svc, pool, q := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
	ctx := context.Background()

	require.NoError(t, svc.RequestPasswordReset(ctx, "alice@example.com"))
	require.NoError(t, svc.RequestPasswordReset(ctx, "nobody@example.com"))
	require.Len(t, q.Sent(), 1)
	assert.Equal(t, "alice@example.com", q.Sent()[0].To)
	assert.Equal(t, "password_reset", q.Sent()[0].Template)
	assert.Equal(t, "alice", q.Sent()[0].Data["name"])
	assert.True(t, strings.HasPrefix(q.Sent()[0].Data["url"], resetURLPrefix))
	assert.Equal(t, []string{"auth.password_reset_request"}, dbtest.AuditActions(t, pool))

	client := newAuthClient(t, svc)
	for _, email := range []string{"alice@example.com", "nobody@example.com"} {
		res, err := client.RequestPasswordReset(ctx, connect.NewRequest(&werbotv1.RequestPasswordResetRequest{Email: email}))
		require.NoError(t, err)
		assert.True(t, proto.Equal(res.Msg, &werbotv1.RequestPasswordResetResponse{}))
	}
}

func TestResetPassword(t *testing.T) {
	svc, pool, q := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
	ctx := context.Background()
	token := requestReset(t, svc, q)

	assert.ErrorIs(t, svc.ResetPassword(ctx, token, "elevenchars"), apperr.ErrInvalidArgument)
	require.NoError(t, svc.ResetPassword(ctx, token, "new correct horse"), "a rejected password does not spend the token")

	_, err := svc.Login(ctx, "alice@example.com", "new correct horse", "test")
	require.NoError(t, err)
	_, err = svc.Login(ctx, "alice@example.com", testPassword, "test")
	assert.ErrorIs(t, err, apperr.ErrUnauthenticated)

	assert.ErrorIs(t, svc.ResetPassword(ctx, token, "another correct horse"), apperr.ErrNotFound)
	assert.ErrorIs(t, svc.ResetPassword(ctx, "no-such-token", "another correct horse"), apperr.ErrNotFound)
	assert.Contains(t, dbtest.AuditActions(t, pool), "auth.password_reset")
}

func TestResetPasswordRevokesSessions(t *testing.T) {
	svc, pool, q := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
	ctx := context.Background()
	_, sessionToken := loginCtx(t, svc, "alice")

	require.NoError(t, svc.ResetPassword(ctx, requestReset(t, svc, q), "new correct horse"))
	_, err := svc.AuthenticateSession(ctx, sessionToken)
	assert.ErrorIs(t, err, apperr.ErrUnauthenticated)
}

// revokeReasons lists revoke_reason of every cli_session, oldest first; "" is live.
func revokeReasons(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), "SELECT coalesce(revoke_reason, '') FROM cli_session ORDER BY created_at")
	require.NoError(t, err)
	reasons, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return reasons
}

// runEnds records the calls of DeprovisionDeps.EndSessionRuns: the CLI
// sessions a revoke passed and the reason of each call.
type runEnds struct {
	ids     []uuid.UUID
	reasons []string
}

// recordRunEnds wires a runEnds as svc's DeprovisionDeps.EndSessionRuns.
func recordRunEnds(svc *Service) *runEnds {
	r := &runEnds{}
	svc.SetDeprovisionDeps(DeprovisionDeps{EndSessionRuns: func(_ context.Context, _ pgx.Tx, ids []uuid.UUID, reason string) error {
		r.ids = append(r.ids, ids...)
		r.reasons = append(r.reasons, reason)
		return nil
	}})
	return r
}

// revokedIDs lists the cli_sessions revoked for reason.
func revokedIDs(t *testing.T, pool *pgxpool.Pool, reason string) []uuid.UUID {
	t.Helper()
	rows, err := pool.Query(context.Background(), "SELECT id FROM cli_session WHERE revoke_reason = $1", reason)
	require.NoError(t, err)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	return ids
}

func TestResetPasswordRevokesCLISessions(t *testing.T) {
	s := newCLIStand(t)
	org := seedOrg(t, s.pool, "Acme")
	alice := seedUser(t, s.pool, org, "alice", principal.RoleOwner)
	tokens := []cliTokens{s.cliLogin(t, org, alice), s.cliLogin(t, org, alice)}
	ends := recordRunEnds(s.svc)

	require.NoError(t, s.svc.ResetPassword(context.Background(), requestReset(t, s.svc, s.q), "new correct horse"))
	assert.Equal(t, []string{"password_reset", "password_reset"}, revokeReasons(t, s.pool))
	assert.ElementsMatch(t, revokedIDs(t, s.pool, "password_reset"), ends.ids, "the runs of every revoked session end")
	assert.Equal(t, []string{"password_reset"}, ends.reasons)
	for _, tr := range tokens {
		assert.Equal(t, "invalid_grant", s.refresh(t, tr.RefreshToken).Error)
		_, ok := whoami(t, s.srv, bearerHeader(tr.AccessToken))
		assert.False(t, ok)
	}
}

func TestChangePasswordRevokesCLISessions(t *testing.T) {
	s := newCLIStand(t)
	org := seedOrg(t, s.pool, "Acme")
	alice := seedUser(t, s.pool, org, "alice", principal.RoleOwner)
	cookieCtx, _ := loginCtx(t, s.svc, "alice")
	t1 := s.cliLogin(t, org, alice)
	s.cliLogin(t, org, alice)
	ctx := context.Background()
	ends := recordRunEnds(s.svc)

	bearerCtx := principal.With(ctx, s.asBearer(t, t1.AccessToken, principal.RoleOwner))
	require.NoError(t, s.svc.ChangePassword(bearerCtx, testPassword, "new correct horse"))
	assert.Equal(t, []string{"", "password_reset"}, revokeReasons(t, s.pool), "the calling CLI session stays")
	_, ok := whoami(t, s.srv, bearerHeader(t1.AccessToken))
	assert.True(t, ok)

	require.NoError(t, s.svc.ChangePassword(cookieCtx, "new correct horse", "third correct horse"))
	assert.Equal(t, []string{"password_reset", "password_reset"}, revokeReasons(t, s.pool), "a browser change ends every CLI session")
	assert.ElementsMatch(t, revokedIDs(t, s.pool, "password_reset"), ends.ids, "the runs of every revoked session end")
	assert.Equal(t, []string{"password_reset", "password_reset"}, ends.reasons)
}
