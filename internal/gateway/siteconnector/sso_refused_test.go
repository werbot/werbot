package siteconnector

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

const pgadminHeader = "X-Pgadmin-Webserver-Secret"

// Without the shared secret of the preset no session opens and the application
// is not called; the error names the header and never a value.
func TestHeaderSSOSecretRequired(t *testing.T) {
	log := logs(t)
	e := newEnv(t, ssoConfig("pgadmin"), nil)
	e.s.Secret = headersSecret(`{"x-pgadmin-webserver-secret":"` + marker + `"}`)
	got := received(t, e, gateway.SessionHooks{}, forgedHeaders([]string{pgadminHeader, "X-Remote-User"}))
	assertNoForged(t, got)
	assert.True(t, len(got[pgadminHeader]) == 1 && got[pgadminHeader][0] == marker, "positive control: the application gets the secret, once")
	assert.Equal(t, []string{"alice"}, got["X-Remote-User"])

	for name, secret := range map[string]gateway.Secret{
		"another header": headersSecret(`{"X-Other":"` + marker + `"}`),
		"empty":          headersSecret(`{"X-Other":"` + marker + `","` + pgadminHeader + `":""}`),
		"blank":          headersSecret(`{"X-Other":"` + marker + `","` + pgadminHeader + `":" "}`),
		"unreadable":     headersSecret(`{"` + pgadminHeader + `":"` + marker),
		"another kind":   basicSecret(),
		"none":           {},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, ssoConfig("pgadmin"), nil)
			e.s.Secret = secret
			_, err := open(t, e, gateway.SessionHooks{})
			require.EqualError(t, err, "site: header SSO secret "+pgadminHeader+" is not configured")
			assert.Zero(t, e.dialCount())
		})
	}
	assert.False(t, strings.Contains(log.String(), marker), "the secret reaches no log")
}

func TestHeaderSSOWithoutAckRefused(t *testing.T) {
	e := newEnv(t, ssoConfig("gitea"), nil)
	e.s.Secret = gateway.Secret{}
	assert.Equal(t, []string{"alice"}, received(t, e, gateway.SessionHooks{}, nil)["X-Webauth-User"], "positive control")

	e = newEnv(t, func(c *sitev1.Config) { c.Preset = "gitea" }, nil)
	_, err := open(t, e, gateway.SessionHooks{})
	require.ErrorContains(t, err, "site: header SSO requires acknowledgement")
	assert.Zero(t, e.dialCount())
}

// The credential of the resource cannot say who the user is: a name that is
// only near the identity header would reach the application beside it, and a
// role header would stand where the user has no role.
func TestCredentialSetsNoIdentity(t *testing.T) {
	open := func(preset, header string) error {
		e := newEnv(t, ssoConfig(preset), nil)
		e.s.Secret = headersSecret(`{"` + header + `":"` + marker + `"}`)
		_, err := open(t, e, gateway.SessionHooks{})
		return err
	}
	require.NoError(t, open("opensearch-dashboards", "X-Tenant"), "positive control: another header")
	for _, header := range append(spellings("x-proxy-user"), spellings("x-proxy-roles")...) {
		name := strings.ReplaceAll(strings.ToLower(header), "_", "-")
		assert.EqualError(t, open("opensearch-dashboards", header), "site: the credential must not set the header SSO header "+name)
	}
}

// A login that would reach the application as another one opens no session, and
// the error does not repeat it.
func TestIdentityHeaderValue(t *testing.T) {
	try := func(login string) error {
		e := newEnv(t, ssoConfig("gitea"), nil)
		e.s.User.Login, e.s.Secret = login, gateway.Secret{}
		_, err := open(t, e, gateway.SessionHooks{})
		assert.Zero(t, e.dialCount())
		return err
	}
	for _, login := range []string{"alice", "a.b+c@example.test", "Alice Smith", "{role}"} {
		require.NoError(t, try(login), "positive control: %q", login)
	}
	for name, login := range map[string]string{ // the values are those of site.HeaderValue
		"empty": "", "space after": "alice ", "line feed": "alice\nb",
	} {
		assert.EqualError(t, try(login), "site: header X-WEBAUTH-USER cannot carry its value", name)
	}
}

// An application that sends back what the gateway sent it shows an agent
// neither the shared secret nor the assertion.
func TestSignOnSecretsMaskedForAgent(t *testing.T) {
	allow := &connectortest.PDP{Rule: func(gateway.AccessRequest) gateway.Decision { return gateway.Decision{Allow: true} }}
	for _, c := range []struct{ preset, sent, value string }{
		{"pgadmin", pgadminHeader, marker}, {"pgadmin", pgadminHeader, marker + " "}, {"kibana", "Authorization", marker},
	} {
		preset, sent := c.preset, c.sent
		e := newEnv(t, func(c *sitev1.Config) { ssoConfig(preset)(c); c.LogBodies = true }, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Echo", r.Header.Get(sent))
		})
		e.s.Secret = headersSecret(`{"` + pgadminHeader + `":"` + c.value + `"}`)
		echo := func(h gateway.SessionHooks) (got string) {
			t.Run(preset, func(t *testing.T) { // its end closes the handler, so the querylog is complete
				hd, err := open(t, e, h)
				require.NoError(t, err)
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodPost, "https://app.apps.example.test/"+marker, strings.NewReader(`{"note":"`+marker+`"}`))
				r.Header.Set("Content-Type", "application/json")
				hd.ServeHTTP(w, r)
				require.Equal(t, http.StatusOK, w.Code)
				got = w.Header().Get("X-Echo")
			})
			return got
		}
		person := echo(gateway.SessionHooks{PDP: allow})
		assert.True(t, strings.Contains(person, marker) || strings.HasSuffix(person, ".sig"), "positive control: a person sees the echo")
		agent := echo(gateway.SessionHooks{PDP: allow, Limits: &gateway.AgentLimits{MaxQueries: 9, MaxResultBytes: 1024}})
		assert.Contains(t, []string{"[masked]", "Bearer [masked]"}, agent, preset)
		es := e.rec.Entries()
		require.Len(t, es, 2)
		for _, en := range es {
			assert.Equal(t, `{"note":"[masked]"}`, en.Body)
			en.Full = "" // the text it is classified by, which is never written
			assert.False(t, strings.Contains(fmt.Sprintf("%+v", en), marker), "the secret is in the querylog")
		}
	}
}
