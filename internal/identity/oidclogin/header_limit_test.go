package oidclogin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClientHeaderLimit: a server without a client in its Config reads at most 64 KiB of
// headers from an identity provider, which may be at a private address.
func TestClientHeaderLimit(t *testing.T) {
	size := 60 << 10
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Filler", strings.Repeat("a", size))
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"issuer": srv.URL, "authorization_endpoint": srv.URL + "/auth",
			"token_endpoint": srv.URL + "/token", "jwks_uri": srv.URL + "/keys"}))
	}))
	defer srv.Close()
	discover := func() error {
		_, _, err := relyingParty(t.Context(), Config{WebURL: "https://werbot.example.test"}, IdP{Issuer: srv.URL, ClientID: "c", Scopes: DefaultScopes})
		return err
	}
	require.NoError(t, discover())
	size = 65 << 10
	require.ErrorContains(t, discover(), "exceeded 65536 bytes")
}
