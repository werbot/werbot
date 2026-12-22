package siteconnector

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/connector/site/presets"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/httpproxy"
)

// forged is what a client writes into a header of the gateway.
const forged = "forged-by-the-client"

// assertion is the hook the pipeline gives every session of a site.
func assertion(context.Context) (gateway.Secret, error) {
	return gateway.Secret{Kind: "jwt", Value: []byte(testJWT(time.Now().Add(5 * time.Minute)))}, nil
}

// ssoConfig is a config with preset as an admin may save it.
func ssoConfig(preset string) func(*sitev1.Config) {
	return func(c *sitev1.Config) { c.Preset, c.HeaderSsoAck, c.AllowWebsocket = preset, true, true }
}

func headersSecret(json string) gateway.Secret {
	return gateway.Secret{Kind: "headers", Value: []byte(json)}
}

// secretFor is a credential the preset p works with.
func secretFor(p presets.Preset) gateway.Secret {
	if p.Inject.SecretHeader != "" {
		return headersSecret(`{"` + p.Inject.SecretHeader + `":"` + marker + `"}`)
	}
	return gateway.Secret{}
}

// open is the handler of e under the hooks h, or why there is none.
func open(t *testing.T, e *env, h gateway.SessionHooks) (http.Handler, error) {
	t.Helper()
	e.s.Kind = gateway.KindHTTP
	if h.Assertion == nil {
		h.Assertion = assertion
	}
	hd, err := New().Handler(gateway.WithHooks(t.Context(), h), e.s)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { require.NoError(t, hd.(io.Closer).Close()) })
	return hd, nil
}

// received sends a request with the headers h through e and returns those the
// application got.
func received(t *testing.T, e *env, hooks gateway.SessionHooks, h http.Header) http.Header {
	t.Helper()
	hd, err := open(t, e, hooks)
	require.NoError(t, err)
	r := httptest.NewRequest(http.MethodGet, "https://app.apps.example.test/x", nil)
	for k, vs := range h {
		r.Header[k] = vs
	}
	w := httptest.NewRecorder()
	hd.ServeHTTP(w, r)
	require.Equal(t, http.StatusOK, w.Code)
	got := e.requests()
	require.NotEmpty(t, got)
	return got[len(got)-1].Header
}

// spellings are the names a client may write for the header name.
func spellings(name string) []string {
	under := strings.ReplaceAll(name, "-", "_")
	return []string{name, http.CanonicalHeaderKey(name), strings.ToLower(name), strings.ToUpper(name), under, strings.ToLower(under), strings.ToUpper(under)}
}

// signOnNames are the headers by which the application of p could learn who the
// user is, their role or that the gateway asks.
func signOnNames(p presets.Preset) []string {
	names := []string{httpproxy.AssertionHeader}
	for name := range p.Inject.Identity {
		names = append(names, name)
	}
	for _, name := range []string{p.Inject.SecretHeader, p.Inject.JWTHeader} {
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

func forgedHeaders(names []string) http.Header {
	h := http.Header{"X-Custom": {"kept"}}
	for _, name := range names {
		for _, s := range spellings(name) {
			h[s] = []string{forged, forged}
		}
	}
	return h
}

func assertNoForged(t *testing.T, h http.Header) {
	t.Helper()
	assert.Equal(t, "kept", h.Get("X-Custom"), "positive control: another header passes")
	for k, vs := range h {
		assert.NotContains(t, strings.Join(vs, " "), forged, k)
	}
}

// No client copy of a header by which the application of a preset knows its
// users arrives, whether or not the request is checked; the catalogue lists each.
func TestPresetHeadersStripped(t *testing.T) {
	allow := &connectortest.PDP{Rule: func(gateway.AccessRequest) gateway.Decision { return gateway.Decision{Allow: true} }}
	for _, p := range presets.All() {
		h := forgedHeaders(signOnNames(p))
		if p.Inject.JWTHeader == "Authorization" { // every session without pass_authorization drops it
			delete(h, "Authorization")
			delete(h, "authorization")
			delete(h, "AUTHORIZATION")
		}
		httpproxy.Strip(h, p.Strip)
		assert.Equal(t, http.Header{"X-Custom": {"kept"}}, h, p.Name)
		if p.Unavailable() != "" {
			continue
		}
		for name, hooks := range map[string]gateway.SessionHooks{"free": {PDP: &free{}}, "checked": {PDP: allow}} {
			t.Run(p.Name+" "+name, func(t *testing.T) {
				e := newEnv(t, ssoConfig(p.Name), nil)
				e.s.Secret = secretFor(p)
				assertNoForged(t, received(t, e, hooks, forgedHeaders(append(signOnNames(p), p.Strip...))))
			})
		}
	}
}

// What a preset names for its sign-on is stripped, also when neither the
// default list nor its own names it.
func TestSignOnHeadersStripped(t *testing.T) {
	names := signOnHeaders(presets.Preset{Strip: []string{"X-Extra-*"}, Inject: presets.Inject{
		Identity: map[string]string{"X-Who": "{login}", "X-Part": "{role}"}, SecretHeader: "X-Proof", JWTHeader: "Authorization"}})
	h := forgedHeaders([]string{"X-Extra-One", "X-Who", "X-Part", "X-Proof", "Authorization"})
	httpproxy.Strip(h, names)
	assert.Equal(t, http.Header{"X-Custom": {"kept"}}, h)
}

func TestHeaderSSOIdentityFromSession(t *testing.T) {
	ops := uuid.New()
	for _, c := range []struct {
		name  string
		teams []uuid.UUID
		role  string
	}{{"member of ops", []uuid.UUID{uuid.New(), ops}, "Admin"}, {"no rule", []uuid.UUID{uuid.New()}, "Viewer"}} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, func(cfg *sitev1.Config) {
				ssoConfig("grafana-proxy")(cfg)
				cfg.RoleRules = []*sitev1.RoleRule{{TeamId: ops.String(), Role: "Admin"}}
			}, nil)
			e.s.User.TeamIDs, e.s.Secret = c.teams, gateway.Secret{}
			h := forgedHeaders([]string{"X-WEBAUTH-USER", "X-WEBAUTH-ROLE"})
			h["Connection"] = []string{"X-WEBAUTH-USER, X-Webauth-Role"} // names what a hop may drop
			got := received(t, e, gateway.SessionHooks{}, h)
			assertNoForged(t, got)
			assert.Equal(t, []string{"alice"}, got["X-Webauth-User"])
			assert.Equal(t, []string{c.role}, got["X-Webauth-Role"])
		})
	}
}

// An upgrade to a WebSocket carries the same headers as any other request.
func TestHeaderSSOWebSocket(t *testing.T) {
	e := newEnv(t, ssoConfig("grafana-proxy"), nil)
	e.s.Secret = gateway.Secret{}
	h := forgedHeaders([]string{"X-WEBAUTH-USER", "X-WEBAUTH-ROLE"})
	h["Connection"], h["Upgrade"] = []string{"Upgrade, X-Webauth-User"}, []string{"websocket"}
	got := received(t, e, gateway.SessionHooks{}, h)
	assert.Equal(t, "websocket", got.Get("Upgrade"), "positive control: it is an upgrade")
	assertNoForged(t, got)
	assert.Equal(t, []string{"alice"}, got["X-Webauth-User"])
	assert.Equal(t, []string{"Viewer"}, got["X-Webauth-Role"])
}

func TestRoleHeaderOmittedWhenEmpty(t *testing.T) {
	ops := uuid.New()
	for role, want := range map[string][]string{"": nil, "network": {"network"}} {
		e := newEnv(t, func(c *sitev1.Config) {
			ssoConfig("netbox")(c)
			if role != "" {
				c.RoleRules = []*sitev1.RoleRule{{TeamId: ops.String(), Role: role}}
			}
		}, nil)
		e.s.User.TeamIDs, e.s.Secret = []uuid.UUID{ops}, gateway.Secret{}
		got := received(t, e, gateway.SessionHooks{}, forgedHeaders([]string{"Remote-User-Group"}))
		assertNoForged(t, got)
		assert.Equal(t, []string{"alice"}, got["Remote-User"])
		assert.Equal(t, want, got["Remote-User-Group"])
	}
}

// A preset that signs users in with the JWT gets it with jwt off in the config;
// kibana as a bearer token, in place of the client's Authorization.
func TestPresetJWTAlwaysOn(t *testing.T) {
	for preset, header := range map[string]string{"grafana": httpproxy.AssertionHeader, "jenkins": httpproxy.AssertionHeader, "kibana": "Authorization", "gitea": ""} {
		t.Run(preset, func(t *testing.T) {
			e := newEnv(t, ssoConfig(preset), nil)
			e.s.Secret = headersSecret(`{"ES-Client-Authentication":"SharedSecret ` + marker + `"}`)
			h := forgedHeaders([]string{httpproxy.AssertionHeader})
			h["Authorization"] = []string{forged}
			got := received(t, e, gateway.SessionHooks{}, h)
			assertNoForged(t, got)
			for _, name := range []string{httpproxy.AssertionHeader, "Authorization"} {
				if name != header {
					assert.Empty(t, got[name], name)
					continue
				}
				require.Len(t, got[name], 1)
				token, bearer := strings.CutPrefix(got[name][0], "Bearer ")
				assert.Equal(t, name == "Authorization", bearer)
				assert.True(t, strings.HasSuffix(token, ".sig"), "the assertion of the session")
			}
			assert.True(t, got.Get("ES-Client-Authentication") == "SharedSecret "+marker, "the credential of the resource arrives")
		})
	}
}
