package siteconnector

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// free is a policy without a rule for the session's requests.
type free struct{ connectortest.PDP }

func (*free) QueryProfile(gateway.AccessRequest) gateway.QueryProfile { return gateway.QueryProfile{} }

// serve sends one request through the handler of e under the hooks h and
// closes it, so the querylog is complete. The assertion is there as in every
// session of a site.
func serve(t *testing.T, e *env, h gateway.SessionHooks, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	e.s.Kind = gateway.KindHTTP
	h.Assertion = assertion
	hd, err := New().Handler(gateway.WithHooks(t.Context(), h), e.s)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	hd.ServeHTTP(w, httptest.NewRequest(method, "https://app.apps.example.test"+path, nil))
	require.NoError(t, hd.(io.Closer).Close())
	return w
}

// Every session has its Guard: a person without rules is not decided but
// logged with its preset's class, a session with rules is decided as site.query with the
// rules of the resource's preset.
func TestSiteGuardAlwaysBuilt(t *testing.T) {
	grafana := func(c *sitev1.Config) { c.Preset = "grafana" }
	e := newEnv(t, grafana, nil)
	pdp := &free{}
	require.Equal(t, http.StatusOK, serve(t, e, gateway.SessionHooks{PDP: pdp}, http.MethodGet, "/api/health").Code)
	assert.Empty(t, pdp.Requests())
	es := e.rec.Entries()
	require.Len(t, es, 1)
	assert.Equal(t, []string{"read"}, es[0].Classes)

	e = newEnv(t, nil, nil) // the same path is of another class with another preset
	require.Equal(t, http.StatusOK, serve(t, e, gateway.SessionHooks{PDP: pdp}, http.MethodGet, "/api/admin/users").Code)
	assert.Equal(t, []string{"read"}, e.rec.Entries()[0].Classes)
	e = newEnv(t, grafana, nil)
	require.Equal(t, http.StatusOK, serve(t, e, gateway.SessionHooks{PDP: pdp}, http.MethodGet, "/api/admin/users").Code)
	assert.Equal(t, []string{"admin"}, e.rec.Entries()[0].Classes)

	deny := &connectortest.PDP{Rule: func(gateway.AccessRequest) gateway.Decision { return gateway.Decision{} }}
	e = newEnv(t, grafana, nil)
	assert.Equal(t, http.StatusForbidden, serve(t, e, gateway.SessionHooks{PDP: deny}, http.MethodPost, "/api/admin/users").Code)
	r := deny.Last(t)
	assert.Equal(t, "site.query", r.Action)
	assert.Equal(t, []string{"admin"}, r.Classes)
	assert.Empty(t, e.requests())
}

// The connector wires what a check needs: the body field of the preset's
// rules and the agent's retry mode.
func TestSiteHooksReachProxy(t *testing.T) {
	ask := &connectortest.PDP{Rule: func(gateway.AccessRequest) gateway.Decision {
		return gateway.Decision{Obligations: []string{gateway.ObligationApproval}}
	}}
	e := newEnv(t, func(c *sitev1.Config) { c.Preset = "digitalocean" }, nil)
	// without an Approver an agent's approval is unavailable; a person's would call Approve
	w := serve(t, e, gateway.SessionHooks{PDP: ask, Limits: &gateway.AgentLimits{MaxQueries: 1}}, http.MethodPost, "/v2/droplets/1/actions")
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Equal(t, "POST /v2/droplets/1/actions body:type!", ask.Last(t).Command)
	assert.Empty(t, e.requests())
}

// Over a byte stream a request target that is not a path is refused as on
// the https front.
func TestStreamTargetWithoutPath(t *testing.T) {
	e := newEnv(t, nil, nil)
	srv, cli := net.Pipe()
	e.s.Stream = srv
	served := make(chan error, 1)
	go func() { served <- New().Serve(t.Context(), e.s) }()
	br := bufio.NewReader(cli)
	for _, c := range []struct {
		target string
		status int
		body   string // the upstream's own 400 has another one
	}{{"/api/x", http.StatusOK, "pong"}, {"http:api/x", http.StatusBadRequest, "werbot: ambiguous path\n"}} {
		_, err := io.WriteString(cli, "GET "+c.target+" HTTP/1.1\r\nHost: front.example.test\r\n\r\n")
		require.NoError(t, err)
		res, err := http.ReadResponse(br, nil)
		require.NoError(t, err)
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		assert.Equal(t, c.body, string(b), c.target)
		assert.Equal(t, c.status, res.StatusCode, c.target)
	}
	assert.Len(t, e.requests(), 1)
	require.NoError(t, cli.Close())
	require.NoError(t, <-served)
}
