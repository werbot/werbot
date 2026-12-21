package httpproxy

import (
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

func TestInjectionFor(t *testing.T) {
	for kind, mode := range map[string]string{
		"basic": "basic", "api_key": "bearer", "headers": "headers", "cookie": "cookie", "client_cert": "none", "": "none",
	} {
		sec := gateway.Secret{Kind: kind, Value: []byte("v")}
		assert.Equal(t, Injection{Mode: mode, Secret: sec}, InjectionFor(sec), kind)
	}
}

func TestInjectionModes(t *testing.T) {
	u := newUpstream(t, nil)
	cases := []struct {
		name   string
		sec    gateway.Secret
		client http.Header
		header string
		want   []string
	}{
		{"basic", gateway.Secret{Kind: "basic", Value: []byte(`{"username":"u","password":"p"}`)},
			nil, "Authorization", []string{"Basic " + base64.StdEncoding.EncodeToString([]byte("u:p"))}},
		{"bearer", gateway.Secret{Kind: "api_key", Value: []byte("t")}, nil, "Authorization", []string{"Bearer t"}},
		{"headers replace the client's", gateway.Secret{Kind: "headers", Value: []byte(`{"X-Api-Key":"k"}`)},
			http.Header{"X-Api-Key": {"client"}, "X_api_key": {"client"}}, "X-Api-Key", []string{"k"}},
		{"cookie pairs replace same-name pairs", gateway.Secret{Kind: "cookie", Value: []byte("sid=1")},
			http.Header{"Cookie": {"sid=9; a=2"}}, "Cookie", []string{"a=2; sid=1"}},
		{"cookie without client cookies", gateway.Secret{Kind: "cookie", Value: []byte("sid=1; b=3")},
			nil, "Cookie", []string{"sid=1; b=3"}},
		{"none", gateway.Secret{}, http.Header{"X-Api-Key": {"client"}}, "X-Api-Key", []string{"client"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := proxyTo(t, u, Config{Injection: InjectionFor(c.sec)})
			r := get("/")
			for k, v := range c.client {
				r.Header[k] = v
			}
			require.Equal(t, http.StatusOK, do(p, r).Code)
			got := u.last(t).Header
			assert.Equal(t, c.want, got.Values(c.header))
			if c.header == "X-Api-Key" {
				assert.Empty(t, got.Values("X_api_key"), "a spelling of the injected header passed")
			}
		})
	}
}

func TestInjectionInvalidSecret(t *testing.T) {
	const marker = "secret-marker-5b0e"
	s, _ := session(newUpstream(t, nil).srv)
	for _, sec := range []gateway.Secret{
		{Kind: "basic", Value: []byte(`{"username":"u","password":"` + marker + `",`)},
		{Kind: "headers", Value: []byte(`{"X-Api-Key":` + marker + `}`)},
		{Kind: "cookie", Value: []byte("__Host-werbot_app=" + marker)},
		{Kind: "api_key", Value: []byte(marker + "\r\nX-Injected: 1")},
	} {
		_, err := New(s, Config{Guard: freeGuard(t, s), Upstream: mustURL(t, "http://app.example.test:80"), Injection: InjectionFor(sec)})
		require.Error(t, err, sec.Kind)
		assert.NotContains(t, err.Error(), marker, sec.Kind)
	}
}

func TestClientCertToUpstream(t *testing.T) {
	ca := newCA(t)
	u := newTLSUpstream(t, ca, ca)
	s, _ := session(u.srv)
	up := mustURL(t, "https://upstream.example.test:443")
	for _, c := range []struct {
		name string
		sec  gateway.Secret
		want int
	}{
		{"client_cert credential", gateway.Secret{Kind: "client_cert", Value: ca.issue(t, "")}, http.StatusOK},
		{"no credential", gateway.Secret{}, http.StatusBadGateway},
	} {
		t.Run(c.name, func(t *testing.T) {
			tc, err := UpstreamTLS(up, ca.pem, false, c.sec)
			require.NoError(t, err)
			p, err := New(s, Config{Guard: freeGuard(t, s), Upstream: up, TLS: tc, Injection: InjectionFor(c.sec)})
			require.NoError(t, err)
			defer func() { require.NoError(t, p.Close()) }()
			assert.Equal(t, c.want, do(p, get("/")).Code)
		})
	}
	_, err := UpstreamTLS(mustURL(t, "http://app.example.test:80"), "", false, gateway.Secret{Kind: "client_cert", Value: ca.issue(t, "")})
	assert.Error(t, err, "a client certificate needs an https upstream")
}

func TestUpstreamTLSVerify(t *testing.T) {
	ca := newCA(t)
	u := newTLSUpstream(t, ca, nil)
	s, _ := session(u.srv)
	up := mustURL(t, "https://upstream.example.test:443")
	for _, c := range []struct {
		name   string
		caPEM  string
		skip   bool
		status int
	}{
		{"pinned CA", ca.pem, false, http.StatusOK},
		{"skip verify", "", true, http.StatusOK},
		{"another CA", newCA(t).pem, false, http.StatusBadGateway},
		{"system roots by default", "", false, http.StatusBadGateway},
	} {
		t.Run(c.name, func(t *testing.T) {
			tc, err := UpstreamTLS(up, c.caPEM, c.skip, gateway.Secret{})
			require.NoError(t, err)
			p, err := New(s, Config{Guard: freeGuard(t, s), Upstream: up, TLS: tc})
			require.NoError(t, err)
			defer func() { require.NoError(t, p.Close()) }()
			w := do(p, get("/"))
			assert.Equal(t, c.status, w.Code)
			if c.status == http.StatusBadGateway {
				assert.Equal(t, "werbot: upstream unavailable\n", w.Body.String())
			}
		})
	}
	// Without a TLS config the transport still verifies against the system roots.
	p, err := New(s, Config{Guard: freeGuard(t, s), Upstream: up})
	require.NoError(t, err)
	defer func() { require.NoError(t, p.Close()) }()
	assert.Equal(t, http.StatusBadGateway, do(p, get("/")).Code)
}

func TestJWTHeader(t *testing.T) {
	u := newUpstream(t, nil)
	calls := 0
	p := proxyTo(t, u, Config{JWT: true, Assertion: func() (string, error) { calls++; return "assertion-value", nil }})
	r := get("/")
	r.Header.Set(AssertionHeader, "client-copy")
	r.Header.Set(strings.ReplaceAll(strings.ToLower(AssertionHeader), "-", "_"), "client-copy")
	require.Equal(t, http.StatusOK, do(p, r).Code)
	got := u.last(t).Header
	assert.Equal(t, []string{"assertion-value"}, got.Values(AssertionHeader))
	assert.Empty(t, got.Values("X_werbot_jwt_assertion"))
	assert.Equal(t, 1, calls)

	off := proxyTo(t, u, Config{})
	r = get("/")
	r.Header.Set(AssertionHeader, "client-copy")
	require.Equal(t, http.StatusOK, do(off, r).Code)
	assert.Empty(t, u.last(t).Header.Values(AssertionHeader))

	before := u.calls()
	failing := proxyTo(t, u, Config{JWT: true, Assertion: func() (string, error) { return "", errors.New("no key") }})
	w := do(failing, get("/"))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Equal(t, "werbot: gateway is not ready, try again later\n", w.Body.String())
	assert.Equal(t, before, u.calls(), "the upstream was called without an assertion")

	s, _ := session(u.srv)
	_, err := New(s, Config{Guard: freeGuard(t, s), Upstream: mustURL(t, "http://app.example.test:80"), JWT: true})
	assert.Error(t, err, "JWT without Assertion")
}
