package relay

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
)

const fuzzToken = "Bearer good"

// FuzzRelayOpen: whatever the pool id and the Authorization header, the route
// upgrades (101) or answers 401, 404 or 429; only the known pool with the
// valid token is upgraded.
func FuzzRelayOpen(f *testing.F) {
	own := uuid.New()
	for _, id := range []string{own.String(), "{" + own.String() + "}", "urn:uuid:" + own.String(), uuid.Nil.String(), "x", "../x", "a/b", "\x00", "%"} {
		f.Add(id, fuzzToken, false)
		f.Add(id, fuzzToken, true)
		f.Add(id, "Basic x", false)
	}
	srv, limit := fuzzServer(f, own)
	f.Fuzz(func(t *testing.T, pool, authz string, limited bool) {
		limit.Store(limited)
		status, ok := upgradeOf(srv.URL+"/v1/ssh/"+url.PathEscape(pool), authz)
		if !ok {
			t.Skip()
		}
		if !slices.Contains([]int{http.StatusSwitchingProtocols, http.StatusUnauthorized, http.StatusNotFound, http.StatusTooManyRequests}, status) {
			t.Fatalf("pool %q: status %d", pool, status)
		}
		id, err := uuid.Parse(pool)
		if want := err == nil && id == own && authz == fuzzToken && !limited; want != (status == http.StatusSwitchingProtocols) {
			t.Fatalf("pool %q, authorization %q, limited %v: status %d", pool, authz, limited, status)
		}
	})
}

// fuzzServer serves the SSH route without a database: the pool own exists,
// fuzzToken is the only valid token, and limited opens are over the rate limit.
func fuzzServer(f *testing.F, own uuid.UUID) (srv *httptest.Server, limited *atomic.Bool) {
	f.Helper()
	r := New(nil, newCA(f), &fakeTickets{m: map[uuid.UUID]Ticket{}, pool: own, err: apperr.ErrPermissionDenied},
		Config{InstanceID: uuid.New()}, slog.New(slog.DiscardHandler))
	r.registered.Store(true)
	limited = &atomic.Bool{}
	r.allow = func(context.Context, string, int) (bool, error) { return !limited.Load(), nil }
	anyone, member := sshRoute(r, nil), sshRoute(r, &cli)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") == fuzzToken { // identity.Middleware sets the principal of a valid token
			member.ServeHTTP(w, req)
			return
		}
		anyone.ServeHTTP(w, req)
	}))
	f.Cleanup(srv.Close)
	return srv, limited
}

// upgradeOf is the status of a WebSocket upgrade of url; false when net/http
// does not send it or the mux redirects it (it cleans "." and ".." out of the
// path), so the route is not reached.
func upgradeOf(url, authz string) (status int, ok bool) {
	req, err := http.NewRequest(http.MethodGet, url, http.NoBody)
	if err != nil {
		return 0, false
	}
	for k, v := range map[string]string{"Authorization": authz, "X-Forwarded-For": sshIP, "Connection": "Upgrade", "Upgrade": "websocket",
		"Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ=="} {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return 0, false
	}
	_ = res.Body.Close()
	return res.StatusCode, res.StatusCode != http.StatusMovedPermanently && res.StatusCode != http.StatusTemporaryRedirect
}
