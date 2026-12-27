package modules

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

const (
	noAdmin   = "instance admin required: permission denied"
	lostAdmin = "you are no longer an instance admin: permission denied"
)

// adminStand is a module with two organizations; the owner and the admin of a and the
// owner of b are instance admins.
type adminStand struct {
	pool *pgxpool.Pool
	h    sdk.Host
	auth sdk.Auth
	a, b dbtest.Fixture
}

func newAdminStand(t *testing.T) adminStand {
	t.Helper()
	pool, _ := dbtest.New(t)
	h := keepHost(t, Config{Pool: pool}, sdk.Module{Name: "t"})
	s := adminStand{pool: pool, h: h, auth: h.Auth(), a: dbtest.Seed(t, pool), b: dbtest.Seed(t, pool)}
	_, err := dbtest.SystemPool(t, pool).Exec(t.Context(), "UPDATE users SET instance_admin = true WHERE id = ANY($1)",
		[]uuid.UUID{s.a.OwnerID, s.a.AdminID, s.b.OwnerID})
	require.NoError(t, err)
	return s
}

// asAdmin is a call of userID, an instance admin with a session that is not bound to f.
func asAdmin(t *testing.T, f dbtest.Fixture, userID uuid.UUID) context.Context {
	t.Helper()
	p := f.Principal(userID)
	p.InstanceAdmin = true
	return principal.With(t.Context(), p)
}

// still is what StillInstanceAdmin answers to the caller of ctx in a Host.System transaction.
func (s adminStand) still(ctx context.Context) error {
	return s.h.System(ctx, "module:t:operator", func(tx pgx.Tx) error { return s.auth.StillInstanceAdmin(ctx, tx) })
}

// remove takes the right of userID away as the owner of b, then runs then before the commit.
func (s adminStand) remove(ctx context.Context, userID uuid.UUID, then func()) error {
	svc := identity.New(s.pool, nil, identity.Config{Logger: slog.New(slog.DiscardHandler)})
	return dbx.System(ctx, s.pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
		_, err := svc.RemoveInstanceAdmin(ctx, tx, s.b.OwnerID, userID)
		if err == nil {
			then()
		}
		return err
	})
}

// waitsForInstallation waits until a transaction waits for the lock of the installation.
func (s adminStand) waitsForInstallation(t *testing.T, login *pgxpool.Pool) {
	t.Helper()
	require.Eventually(t, func() bool {
		var yes bool
		return login.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND starts_with(query, 'SELECT FROM installation'))`).Scan(&yes) == nil && yes
	}, 20*time.Second, 10*time.Millisecond)
}

func assertRefused(t *testing.T, err error, code connect.Code, msg, name string) {
	t.Helper()
	var ce *connect.Error
	require.ErrorAs(t, err, &ce, name)
	assert.Equal(t, code, ce.Code(), name)
	assert.Equal(t, msg, ce.Message(), name)
}

// refusedCallers are the callers whom RequireInstanceAdmin and StillInstanceAdmin refuse
// alike, though the database has the flag of the owner of a.
func (s adminStand) refusedCallers(t *testing.T, check func(ctx context.Context) error) {
	t.Helper()
	assertRefused(t, check(t.Context()), connect.CodeUnauthenticated, "unauthenticated", "no caller")
	assertRefused(t, check(sessionCtx(t, s.pool, s.a.OrgID, s.a.MemberID, -1)), connect.CodePermissionDenied, noAdmin, "member")
	assertRefused(t, check(sessionCtx(t, s.pool, s.a.OrgID, s.a.OwnerID, -1)), connect.CodePermissionDenied, noAdmin,
		"instance admin with a session bound to the organization")
	agent, err := principal.Require(asAdmin(t, s.a, s.a.OwnerID))
	require.NoError(t, err)
	agent.AgentID = new(uuid.New())
	assertRefused(t, check(principal.With(t.Context(), agent)), connect.CodePermissionDenied, noAdmin, "agent token of an instance admin")
}

func TestHostAuthInstanceAdmin(t *testing.T) {
	s := newAdminStand(t)
	for name, ctx := range map[string]context.Context{
		"owner of a": asAdmin(t, s.a, s.a.OwnerID),
		"owner of b": asAdmin(t, s.b, s.b.OwnerID),
	} {
		require.NoError(t, s.auth.RequireInstanceAdmin(ctx), "positive control: %s", name)
	}
	assertRefused(t, s.auth.RequireInstanceAdmin(sessionCtx(t, s.pool, s.b.OrgID, s.b.AdminID, -1)),
		connect.CodePermissionDenied, noAdmin, "admin of the organization only")
	s.refusedCallers(t, s.auth.RequireInstanceAdmin)
}

func TestHostAuthStillInstanceAdmin(t *testing.T) {
	s := newAdminStand(t)
	owner := asAdmin(t, s.a, s.a.OwnerID)
	other := asAdmin(t, s.b, s.b.OwnerID)
	require.NoError(t, s.still(owner), "positive control")
	s.refusedCallers(t, s.still)

	require.NoError(t, s.remove(t.Context(), s.a.OwnerID, func() {}))
	require.NoError(t, s.auth.RequireInstanceAdmin(owner), "control: the call began with the right")
	assertRefused(t, s.still(owner), connect.CodePermissionDenied, lostAdmin, "the right is gone")
	require.NoError(t, s.still(other), "the instance admin of b keeps the right")
}

// TestHostAuthStillInstanceAdminLocks: the check and the removal of the right wait for
// each other, so a change is never made by somebody who has lost the right by its commit.
func TestHostAuthStillInstanceAdminLocks(t *testing.T) {
	s := newAdminStand(t)
	login := dbtest.LoginPool(t, s.pool)

	admin := asAdmin(t, s.a, s.a.AdminID)
	removed := make(chan error, 1)
	require.NoError(t, s.h.System(admin, "module:t:operator", func(tx pgx.Tx) error {
		require.NoError(t, s.auth.StillInstanceAdmin(admin, tx))
		go func() { removed <- s.remove(t.Context(), s.a.AdminID, func() {}) }()
		s.waitsForInstallation(t, login)
		return s.auth.StillInstanceAdmin(admin, tx) // the right is there until the end of tx
	}))
	require.NoError(t, <-removed, "the removal goes on after the change")
	assertRefused(t, s.still(admin), connect.CodePermissionDenied, lostAdmin, "after the removal")

	owner := asAdmin(t, s.a, s.a.OwnerID)
	checked := make(chan error, 1)
	require.NoError(t, s.remove(t.Context(), s.a.OwnerID, func() {
		go func() { checked <- s.still(owner) }()
		s.waitsForInstallation(t, login)
	}))
	assertRefused(t, <-checked, connect.CodePermissionDenied, lostAdmin, "the check waited for the removal")
	require.NoError(t, s.still(asAdmin(t, s.b, s.b.OwnerID)), "the instance admin of b keeps the right")
}

// TestHostAuthStillInstanceAdminFailsClosed: a right that cannot be read under the lock is
// none.
func TestHostAuthStillInstanceAdminFailsClosed(t *testing.T) {
	s := newAdminStand(t)
	owner := asAdmin(t, s.a, s.a.OwnerID)
	err := s.h.InOrg(owner, s.a.OrgID, func(tx pgx.Tx) error { return s.auth.StillInstanceAdmin(owner, tx) })
	assertRefused(t, err, connect.CodeInternal, "internal error", "not a transaction of Host.System")

	require.NoError(t, s.h.System(owner, "module:t:operator", func(held pgx.Tx) error {
		require.NoError(t, s.auth.StillInstanceAdmin(owner, held))
		err := s.h.System(owner, "module:t:operator", func(tx pgx.Tx) error {
			if _, err := tx.Exec(owner, "SET LOCAL lock_timeout = '50ms'"); err != nil {
				return err
			}
			return s.auth.StillInstanceAdmin(owner, tx)
		})
		assertRefused(t, err, connect.CodeUnavailable, "busy, try again later", "the installation is locked")
		return nil
	}))
	require.NoError(t, s.still(owner), "positive control: the lock is free")
}

func TestHostAuthClientIP(t *testing.T) {
	var got netip.Addr
	h := clientip.Middleware([]netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")})(http.HandlerFunc(
		func(_ http.ResponseWriter, r *http.Request) { got = auth{}.ClientIP(r.Context()) }))
	for peer, want := range map[string]string{"10.0.0.1:4711": "203.0.113.7", "198.51.100.9:4711": "198.51.100.9"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
		req.RemoteAddr = peer
		req.Header.Set("X-Forwarded-For", "203.0.113.7")
		h.ServeHTTP(httptest.NewRecorder(), req)
		assert.Equal(t, netip.MustParseAddr(want), got, "peer %s", peer)
	}
	assert.Equal(t, netip.Addr{}, auth{}.ClientIP(t.Context()), "no request")
}
