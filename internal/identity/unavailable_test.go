package identity

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
)

// TestMiddlewareWithoutDatabase: when a cookie or a CLI token cannot be looked up, no path
// that needs a sign-in reaches its handler, and the answer is to try again. The pages and
// the logins of identity providers are served to a caller without a subject.
func TestMiddlewareWithoutDatabase(t *testing.T) {
	s := newCLIStand(t)
	org := seedOrg(t, s.pool, "Acme")
	user := seedUser(t, s.pool, org, "alice", principal.RoleOwner)
	bearer := "Bearer " + s.cliLogin(t, org, user).AccessToken
	cookie := newSessionCookie(sessionIn(t, s.svc, s.pool, user, org), sessionMaxAge, s.svc.cfg.SecureCookies)
	var reached, subject bool
	h := Middleware(s.svc, s.prov)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, subject = principal.From(r.Context())
		reached = true
	}))
	get := func(path string, set func(*http.Request)) *httptest.ResponseRecorder {
		reached, subject = false, false
		r, w := httptest.NewRequest(http.MethodGet, path, nil), httptest.NewRecorder()
		set(r)
		h.ServeHTTP(w, r)
		return w
	}
	credentials := map[string]func(*http.Request){
		"cookie": func(r *http.Request) { r.AddCookie(cookie) },
		"bearer": func(r *http.Request) { r.Header.Set("Authorization", bearer) },
	}
	closed := []string{"/werbot.v1.AuthService/GetSession", "/v1/ssh/x", "/api/terminal", "/api/sessions/x/live", "/api/sessions/x/moderate",
		"/api/recordings/x.cast", "/api/exports/x", "/api/mcp-upstream/callback", "/api/ee/reports/runs/x"}
	open := []string{"/", "/login", "/api/oidc/x/start", "/api/sso/saml/x/start"}
	for name, set := range credentials {
		for _, path := range append(closed, open...) {
			get(path, set)
			require.True(t, reached && subject, "control: %s %s", name, path)
		}
	}
	s.svc.pool.Close()
	for name, set := range credentials {
		for _, path := range closed {
			w := get(path, set)
			assert.False(t, reached, "%s %s", name, path)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code, "%s %s", name, path)
			assert.Equal(t, "5", w.Header().Get("Retry-After"), "%s %s", name, path)
			assert.Empty(t, w.Header().Get("Set-Cookie"), "%s %s", name, path)
		}
		for _, path := range open {
			get(path, set)
			assert.True(t, reached && !subject, "%s %s", name, path)
		}
	}
}
