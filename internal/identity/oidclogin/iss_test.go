package oidclogin

import (
	"log/slog"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckIss(t *testing.T) {
	const issuer = "https://idp.example.test/realms/a"
	for name, c := range map[string]struct {
		query    string
		required bool
		want     error
	}{
		"match":                    {"iss=" + url.QueryEscape(issuer), false, nil},
		"match, required":          {"iss=" + url.QueryEscape(issuer), true, nil},
		"trailing slash":           {"iss=" + url.QueryEscape(issuer+"/"), false, errWrongIssuer},
		"trailing slash, required": {"iss=" + url.QueryEscape(issuer+"/"), true, errWrongIssuer},
		"empty":                    {"iss=", false, errWrongIssuer},
		"repeated":                 {"iss=" + url.QueryEscape(issuer) + "&iss=other", false, errWrongIssuer},
		"missing, required":        {"code=x", true, errMissingIssuer},
		"missing":                  {"code=x", false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			q, err := url.ParseQuery(c.query)
			require.NoError(t, err)
			assert.Equal(t, c.want, checkIss(q, issuer, c.required))
		})
	}
}

// issLogin signs bob in at an IdP that answers with iss mode and advertises
// the parameter or not. It reports whether a session was opened; a refusal
// goes back to the login page and never reaches the token endpoint.
func issLogin(t *testing.T, s *stand, mode string, advertise bool) bool {
	t.Helper()
	s.op.SetIssParam(mode)
	s.op.SetAdvertiseIss(advertise)
	before := s.op.TokenRequests()
	res := s.login("/", nil)
	assert.Equal(t, http.StatusFound, res.StatusCode)
	_, ok := s.session(res)
	if ok {
		assert.Equal(t, "/", res.Location)
		assert.Greater(t, s.op.TokenRequests(), before, "the code was exchanged")
		return true
	}
	assert.Equal(t, loginFailed, res.Location)
	assert.Equal(t, before, s.op.TokenRequests(), "refused before the code exchange")
	return false
}

// A response that names the IdP's issuer signs in, advertised or not.
func TestOIDCCallbackAcceptsMatchingIss(t *testing.T) {
	s, _ := loginStand(t, false)
	assert.True(t, issLogin(t, s, "match", true))
	assert.True(t, issLogin(t, s, "match", false))
}

// A response of another issuer is refused, whether or not discovery
// advertises the parameter.
func TestOIDCCallbackRejectsWrongIss(t *testing.T) {
	s, _ := loginStand(t, false)
	for _, advertise := range []bool{true, false} {
		require.True(t, issLogin(t, s, "match", advertise), "control")
		assert.False(t, issLogin(t, s, "other", advertise), "advertised: %t", advertise)
	}
}

// A response without iss is refused only when discovery advertises the
// parameter: a provider that knows nothing of it keeps working.
func TestOIDCCallbackRequiresIssWhenAdvertised(t *testing.T) {
	s, _ := loginStand(t, false)
	require.True(t, issLogin(t, s, "match", true), "control")
	assert.False(t, issLogin(t, s, "", true), "advertised and missing")
	assert.True(t, issLogin(t, s, "", false), "neither advertised nor sent")
}

// A refused issuer ends the login attempt: the same browser repeats the
// callback with the matching issuer and gets no session.
func TestOIDCIssuerRefusalEndsLogin(t *testing.T) {
	for name, mode := range map[string]string{"wrong": "other", "missing": ""} {
		t.Run(name, func(t *testing.T) {
			s, _ := loginStand(t, false)
			s.op.SetAdvertiseIss(true)
			c := s.browser()
			matching := func(cb *url.URL) string {
				q := cb.Query()
				q.Set("iss", s.op.URL)
				cb.RawQuery = q.Encode()
				return cb.String()
			}
			_, ok := s.session(s.get(c, matching(s.authorize(c, "/"))))
			require.True(t, ok, "control: the matching answer signs this browser in")

			s.op.SetIssParam(mode)
			cb := s.authorize(c, "/")
			before := s.op.TokenRequests()
			require.Equal(t, loginFailed, s.get(c, cb.String()).Location)
			res := s.get(c, matching(cb))
			assert.Equal(t, http.StatusBadRequest, res.StatusCode)
			_, ok = s.session(res)
			assert.False(t, ok)
			assert.Equal(t, before, s.op.TokenRequests())
		})
	}
}

// The warning of a refused issuer names the IdP and the step, never the
// received issuer or the code.
func TestOIDCIssuerRefusalLog(t *testing.T) {
	s, _ := loginStand(t, false)
	logs, prev := &lockedBuffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	s.op.SetIssParam("other")
	var q url.Values
	s.login("/", func(cb *url.URL) { q = cb.Query() })
	require.Contains(t, q.Get("iss"), "other.example.test")
	require.NotEmpty(t, q.Get("code"))
	assert.Contains(t, logs.String(), "idp_id="+s.idp.ID.String())
	assert.Contains(t, logs.String(), "step=issuer")
	assert.NotContains(t, logs.String(), "other.example.test")
	assert.NotContains(t, logs.String(), q.Get("code"))
}
