package identity

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// ipCtx is a request context whose client IP (clientip.From) is ip.
func ipCtx(ip string) context.Context {
	ctx := context.Background()
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.RemoteAddr = ip + ":40000"
	clientip.Middleware(nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctx = r.Context()
	})).ServeHTTP(httptest.NewRecorder(), r)
	return ctx
}

// TestLoginRateLimitPerIPEmail: every attempt of one IP and email counts; past
// LoginPerIPEmail in a minute even the right password is refused, while the
// same email from another IP still reaches the password check.
func TestLoginRateLimitPerIPEmail(t *testing.T) {
	svc, pool, _ := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
	dbtest.OneRateWindow(t, pool)
	a := ipCtx("203.0.113.10")
	for i := range LoginPerIPEmail {
		_, err := svc.Login(a, "alice@example.com", "wrong horse battery", "test")
		require.ErrorIs(t, err, apperr.ErrUnauthenticated, "attempt %d", i+1)
	}
	_, err := svc.Login(a, " Alice@Example.com", testPassword, "test")
	require.ErrorIs(t, err, apperr.ErrResourceExhausted, "the normalized email shares the count")
	assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(apperr.ToConnect(err)))

	b := ipCtx("203.0.113.11")
	_, err = svc.Login(b, "alice@example.com", "wrong horse battery", "test")
	require.ErrorIs(t, err, apperr.ErrUnauthenticated, "another IP: the password is checked")
	_, err = svc.Login(b, "alice@example.com", testPassword, "test")
	require.NoError(t, err)
}

// TestLoginRateLimitPerIP: past LoginPerIP attempts from one IP in a minute,
// any email is refused.
func TestLoginRateLimitPerIP(t *testing.T) {
	svc, pool, _ := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
	dbtest.OneRateWindow(t, pool)
	a := ipCtx("203.0.113.20")
	var wg sync.WaitGroup
	for i := range LoginPerIP {
		wg.Go(func() {
			_, err := svc.Login(a, fmt.Sprintf("user%d@example.com", i), "wrong horse battery", "test")
			assert.ErrorIs(t, err, apperr.ErrUnauthenticated)
		})
	}
	wg.Wait()
	_, err := svc.Login(a, "alice@example.com", testPassword, "test")
	require.ErrorIs(t, err, apperr.ErrResourceExhausted)
	_, err = svc.Login(ipCtx("203.0.113.21"), "alice@example.com", testPassword, "test")
	require.NoError(t, err, "another IP has its own count")
}

// TestResetRateLimit: past ResetPerEmail requests in an hour the request is
// refused; a known and an unknown email answer alike.
func TestResetRateLimit(t *testing.T) {
	svc, pool, q := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
	dbtest.OneRateWindow(t, pool)
	ctx := context.Background()
	for _, email := range []string{"alice@example.com", "nobody@example.com"} {
		for i := range ResetPerEmail {
			require.NoError(t, svc.RequestPasswordReset(ctx, email), "%s request %d", email, i+1)
		}
		err := svc.RequestPasswordReset(ctx, email)
		require.ErrorIs(t, err, apperr.ErrResourceExhausted, email)
		assert.Equal(t, "too many requests", err.Error())
	}
	assert.Len(t, q.Of("password_reset"), ResetPerEmail, "only alice's first requests send email")
	require.ErrorIs(t, svc.RequestPasswordReset(ctx, " ALICE@example.com "), apperr.ErrResourceExhausted, "normalized email")
}

// TestResetRateLimitPerIP: one client asks for resets of LoginPerIP addresses a minute,
// whether or not they have accounts; another client goes on.
func TestResetRateLimitPerIP(t *testing.T) {
	svc, pool, q := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
	dbtest.OneRateWindow(t, pool)
	a := ipCtx("203.0.113.40")
	for i := range LoginPerIP {
		require.NoError(t, svc.RequestPasswordReset(a, fmt.Sprintf("u%d@example.com", i)))
	}
	require.ErrorIs(t, svc.RequestPasswordReset(a, "alice@example.com"), apperr.ErrResourceExhausted)
	require.ErrorIs(t, svc.RequestPasswordReset(a, "nobody@example.com"), apperr.ErrResourceExhausted)
	assert.Empty(t, q.Sent())
	require.NoError(t, svc.RequestPasswordReset(ipCtx("203.0.113.41"), "alice@example.com"))
	assert.Len(t, q.Sent(), 1)
}

// TestSwitchRateLimit: past SwitchPerUser switches of a user in a minute the next one,
// from whichever session, is refused and changes nothing. What is refused before and the
// organization of the session cost nothing, and another user has a count of their own.
func TestSwitchRateLimit(t *testing.T) {
	s := newOrgStand(t, principal.RoleOwner)
	dbtest.OneRateWindow(t, s.pool)
	carol := seedUser(t, s.pool, s.acme, "carol", principal.RoleMember)
	join(t, s.pool, s.other, carol, principal.RoleMember)
	bound := sessionOf(t, s.svc, s.token)
	bound.IdPBound = true
	for range SwitchPerUser {
		token, err := switchTo(t, s.svc, s.token, s.acme)
		require.NoError(t, err)
		require.Empty(t, token, "the organization of the session")
		_, err = s.svc.SwitchOrganization(principal.With(t.Context(), bound), s.other, "test")
		require.ErrorIs(t, err, ErrSwitchRestricted)
	}

	token, orgs := s.token, []uuid.UUID{s.other, s.acme}
	for i := range SwitchPerUser {
		var err error
		token, err = switchTo(t, s.svc, token, orgs[i%2])
		require.NoError(t, err, "switch %d", i+1)
	}
	for _, from := range []string{token, sessionIn(t, s.svc, s.pool, s.alice, s.acme)} {
		_, err := switchTo(t, s.svc, from, s.other)
		require.ErrorIs(t, err, apperr.ErrResourceExhausted)
		assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(apperr.ToConnect(err)))
		assert.True(t, liveSession(t, s.svc, from), "the session goes on")
	}
	same, err := switchTo(t, s.svc, token, s.acme)
	require.NoError(t, err)
	assert.Empty(t, same, "the organization of the session is still no switch")
	assert.Equal(t, SwitchPerUser, count(t, s.pool, "SELECT count(*) FROM audit_event WHERE data->>'method' = 'switch'"))

	_, err = switchTo(t, s.svc, sessionIn(t, s.svc, s.pool, carol, s.acme), s.other)
	require.NoError(t, err, "another user")
}

// TestSwitchLimitComesFirst: the count is over before the transaction of the switch
// begins, so that a refused one locks nothing: both get by with one connection.
func TestSwitchLimitComesFirst(t *testing.T) {
	s := newSwitchStand(t, principal.RoleMember, false)
	cfg := s.svc.pool.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(one.Close)
	ctx, cancel := context.WithTimeout(principal.With(t.Context(), s.p), 10*time.Second)
	defer cancel()
	_, err = New(one, &dbtest.Mails{}, s.svc.cfg).SwitchOrganization(ctx, s.org, "test")
	require.NoError(t, err)
}

// TestRateAllowStoreErrorDenies: when the rate store fails, Login with the
// right password and a password reset of a known email are refused
// (fail-closed): no session, no email.
func TestRateAllowStoreErrorDenies(t *testing.T) {
	svc, pool, q := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
	ctx := context.Background()
	_, err := dbtest.OwnerPool(t, pool).Exec(ctx, "DROP TABLE rate_limit")
	require.NoError(t, err)

	_, err = svc.Login(ipCtx("203.0.113.30"), "alice@example.com", testPassword, "test")
	require.Error(t, err)
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(apperr.ToConnect(err)))
	require.Error(t, svc.RequestPasswordReset(ctx, "alice@example.com"))
	assert.Empty(t, q.Sent())
	var sessions int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM user_session").Scan(&sessions))
	assert.Zero(t, sessions)
}
