package identity

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// The SSH relay is closed to a caller who must enroll a second factor first,
// with a Bearer token too.
func TestMFAGateRelay(t *testing.T) {
	s := newCLIStand(t)
	org := seedOrg(t, s.pool, "Acme")
	alice := seedUser(t, s.pool, org, "alice", principal.RoleMember)
	token := s.cliLogin(t, org, alice).AccessToken
	h := Middleware(s.svc, s.prov)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	get := func(path string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	const relay = "/v1/ssh/0b2c8a52-6b0e-4a0e-9a3b-0d7f8a1f4c11"

	code, _ := get(relay)
	assert.Equal(t, http.StatusNoContent, code, "no second factor asked for")
	setRequireMFA(t, s.svc, "all")
	code, body := get(relay)
	assert.Equal(t, http.StatusForbidden, code)
	assert.Equal(t, "mfa enrollment required\n", body)
	code, _ = get("/v1/sshx")
	assert.Equal(t, http.StatusNoContent, code, "other paths serve the UI, which leads to enrollment")
	dbtest.Fixture{}.TOTP(t, s.pool, s.svc.cfg.Box, alice)
	code, _ = get(relay)
	assert.Equal(t, http.StatusNoContent, code, "enrolled")
}
