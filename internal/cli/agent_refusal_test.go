package cli

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connectcli"
)

// The user reads why the server refused the run, and connect does not try
// again. Any other answer is left to connectcli. No text holds the token.
func TestRunRelayClientRefusals(t *testing.T) {
	h := newHarness(t)
	_, run := exchanged(t, h, 0)
	var status int
	var body, token string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		http.Error(w, body+" "+token, status)
	}))
	defer srv.Close()
	ep := connectcli.Endpoint{RelayURL: "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/ssh/x", HTTPClient: runRelayClient(run)}
	for _, tc := range []struct {
		status int
		body   string
		want   string
		final  bool
	}{
		{401, "unauthenticated", "the server refused the agent run: its token expired or was revoked (401)", true},
		{403, "agent run is not active: failed precondition", "the server refused the agent run: it has ended or is paused (403)", true},
		{403, "agent run not found: not found", "the server refused the agent run: it does not exist (403)", true},
		{403, "agent is frozen: permission denied", "the server refused the agent run: the agent is frozen (403)", true},
		{403, "agent is locked: permission denied", "the server refused the agent run: the agent or the run is locked (403)", true},
		{403, "blocked by a proxy", "the server refused this login (403)", false},
		{404, "not found", "no gateway that supports the relay is online (404)", false},
		{503, "try again later", "try again later (503)", false},
	} {
		status, body = tc.status, tc.body
		_, err := connectcli.Dial(t.Context(), ep)
		require.ErrorContains(t, err, tc.want)
		assert.Equal(t, tc.final, errors.Is(err, connectcli.ErrSignerFinal), tc.body)
		require.NotEmpty(t, token)
		assert.NotContains(t, err.Error(), token)
	}

	// the token stays home when the server is https and its relay is not
	token = ""
	run.Server = "https://werbot.example.com"
	ep.HTTPClient = runRelayClient(run)
	_, err := connectcli.Dial(t.Context(), ep)
	assert.ErrorContains(t, err, "relay needs https")
	assert.Empty(t, token)
}

// The text about a missing second factor passes through runRelayClient.
func TestRunRelayClientKeepsMFAText(t *testing.T) {
	h := newHarness(t)
	_, run := exchanged(t, h, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "mfa enrollment required", http.StatusForbidden)
	}))
	defer srv.Close()
	_, err := connectcli.Dial(t.Context(), connectcli.Endpoint{RelayURL: "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/ssh/x", HTTPClient: runRelayClient(run)})
	assert.ErrorContains(t, err, "requires a second factor")
}
