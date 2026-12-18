package modules

import (
	"context"
	"crypto/sha256"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

func noopInit(context.Context, sdk.Host) error { return nil }

// grants is a license: features absent from it have no grant.
type grants map[sdk.Feature]sdk.Grant

func (g grants) fn(f string) (enforce, configure bool) {
	x := g[sdk.Feature(f)]
	return x.Enforce, x.Configure
}

// newTestHost initializes mods on a new mux with the license g and no
// mutating procedures unless cfg sets them.
func newTestHost(t *testing.T, cfg Config, g grants, mods ...sdk.Module) *http.ServeMux {
	t.Helper()
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Mutating == nil {
		cfg.Mutating = map[string]bool{}
	}
	if cfg.Subscribe == nil {
		cfg.Subscribe = func(string, string, func(context.Context, string)) {}
	}
	cfg.Grant = g.fn
	mux := http.NewServeMux()
	require.NoError(t, New(cfg, mods).Init(t.Context(), mux, nil))
	return mux
}

// serve sends method path with contentType in ctx through h and returns the answer.
func serve(ctx context.Context, h http.Handler, method, path, contentType string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader("{}"))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// sessionCtx inserts a cookie session of userID in orgID whose second factor
// passed mfaAgo ago (< 0: never) and returns the request context
// identity.Middleware builds for it: the principal and its MFA state.
func sessionCtx(t *testing.T, pool *pgxpool.Pool, orgID, userID uuid.UUID, mfaAgo time.Duration) context.Context {
	t.Helper()
	token := uuid.NewString()
	hash := sha256.Sum256([]byte(token))
	sys := dbtest.SystemPool(t, pool)
	var mfaAt *time.Time
	if mfaAgo >= 0 {
		at := time.Now().Add(-mfaAgo)
		mfaAt = &at
	}
	_, err := sys.Exec(t.Context(), `INSERT INTO user_session (token_hash, user_id, org_id, expires_at, mfa_at)
		VALUES ($1, $2, $3, now() + interval '1 hour', $4)`, hash[:], userID, orgID, mfaAt)
	require.NoError(t, err)
	var got context.Context
	mw := identity.Middleware(identity.New(pool, nil, identity.Config{Logger: slog.New(slog.DiscardHandler)}), nil)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody)
	req.AddCookie(&http.Cookie{Name: "werbot_session", Value: token}) //nolint:gosec // a request cookie: attributes are for responses
	mw(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Context() })).ServeHTTP(httptest.NewRecorder(), req)
	require.NotNil(t, got, "session accepted")
	return got
}

func body(t *testing.T, r io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(b)
}
