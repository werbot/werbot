package vault

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk/secrets"
)

func certPEM(s *httptest.Server) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}))
}

// tlsServer serves a fake Vault over TLS (cfg: nil for the defaults) and
// keeps the refused handshakes out of the test log.
func tlsServer(t *testing.T, cfg *tls.Config) *httptest.Server {
	s := httptest.NewUnstartedServer(newFake())
	s.TLS = cfg
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

// otherCA is a self-signed CA certificate unrelated to the httptest one.
func otherCA(t *testing.T) string {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "other"}, IsCA: true,
		BasicConstraintsValid: true, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// echo answers code with a body that repeats the login material, the value
// and the request's token, as a misbehaving Vault might.
func echo(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		reply(w, code, map[string]any{"errors": []string{material, secretValue, r.Header.Get("X-Vault-Token")}})
	}
}

func TestClientIgnoresEnvironment(t *testing.T) {
	var trapped atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { trapped.Add(1) }))
	t.Cleanup(trap.Close)
	self := tlsServer(t, nil)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(ca, []byte(certPEM(self)), 0o600))
	for _, k := range []string{"BAO_ADDR", "VAULT_ADDR", "VAULT_HTTP_PROXY", "HTTPS_PROXY", "HTTP_PROXY"} {
		t.Setenv(k, trap.URL)
	}
	for k, v := range map[string]string{
		"BAO_TOKEN": "env-token", "VAULT_TOKEN": "env-token", "BAO_NAMESPACE": "env-ns", "VAULT_NAMESPACE": "env-ns",
		"VAULT_CLIENT_CERT": filepath.Join(t.TempDir(), "missing.pem"), "VAULT_CLIENT_KEY": filepath.Join(t.TempDir(), "missing.key"),
		"VAULT_WRAP_TTL": "5m", "BAO_WRAP_TTL": "5m", "VAULT_CACERT": ca, "VAULT_SKIP_VERIFY": "true", "BAO_SKIP_VERIFY": "true",
	} {
		t.Setenv(k, v)
	}

	t.Run("plain", func(t *testing.T) {
		f := newFake()
		srv := httptest.NewServer(f)
		t.Cleanup(srv.Close)
		st := jwtStore()
		st.Address = "http://vault.test:8200"
		auth := &dialAuth{fakeAuth: fakeAuth{material: material}, to: srv.Listener.Addr().String()}
		v, err := New().Fetch(t.Context(), st, refMain, auth)
		require.NoError(t, err)
		require.Equal(t, secretValue, string(v))
		require.Zero(t, trapped.Load(), "no request reached the env address or proxy")
		for _, a := range auth.addrs() {
			require.Equal(t, "vault.test:8200", a, "dialed only the store address")
		}
		reqs := f.requests()
		require.Empty(t, reqs[0].header.Get("X-Vault-Token"), "the login carries no token")
		for _, r := range reqs {
			require.Equal(t, "vault.test:8200", r.host)
			require.NotContains(t, r.header, "X-Vault-Namespace")
			require.NotContains(t, r.header, "X-Vault-Wrap-Ttl")
			require.NotEqual(t, "env-token", r.header.Get("X-Vault-Token"))
		}
	})
	t.Run("self-signed without ca_pem", func(t *testing.T) {
		st := jwtStore()
		st.Address = self.URL
		_, err := New().Fetch(t.Context(), st, refMain, &fakeAuth{material: material})
		require.ErrorIs(t, err, secrets.ErrUnavailable)
	})
}

func TestClientNoRedirect(t *testing.T) {
	for _, key := range []string{"PUT /v1/auth/jwt/login", "GET /v1/secret/data/app/db"} {
		t.Run(key, func(t *testing.T) {
			f := newFake()
			f.on[key] = func(w http.ResponseWriter, _ *http.Request) { // a body that would pass for an answer
				w.Header().Set("Location", "http://evil.test/v1/secret/data/app/db")
				reply(w, http.StatusTemporaryRedirect, map[string]any{"auth": map[string]any{"client_token": "tok-x"},
					"data": map[string]any{"data": map[string]any{"password": "redirected"}}})
			}
			p, rt := memProvider(f)
			rt.by["evil.test"] = newFake()
			_, err := p.Fetch(t.Context(), jwtStore(), refMain, &fakeAuth{material: material})
			require.ErrorIs(t, err, secrets.ErrUnavailable)
			require.False(t, rt.asked("evil.test"), "the redirect target got a request")
		})
	}
}

func TestClientTLS(t *testing.T) {
	srv := tlsServer(t, nil)
	old := tlsServer(t, &tls.Config{MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11}) //nolint:gosec // a TLS 1.1 server the client must refuse
	for _, tc := range []struct {
		name, addr, ca string
		ok             bool
	}{
		{"ca_pem trusted", srv.URL, certPEM(srv), true},
		{"other ca", srv.URL, otherCA(t), false},
		{"bad ca_pem", srv.URL, "not a pem", false},
		{"tls 1.1", old.URL, certPEM(old), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := jwtStore()
			st.Address, st.CAPEM = tc.addr, tc.ca
			_, err := New().Fetch(t.Context(), st, refMain, &fakeAuth{material: material})
			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, secrets.ErrUnavailable)
		})
	}
}

func TestFetchUsesAuthDialer(t *testing.T) {
	srv := httptest.NewServer(newFake())
	t.Cleanup(srv.Close)
	st := jwtStore()
	st.Address = "http://vault.invalid:8200" // resolves nowhere: only the dialer reaches the fake
	auth := &dialAuth{fakeAuth: fakeAuth{material: material}, to: srv.Listener.Addr().String()}
	v, err := New().Fetch(t.Context(), st, refMain, auth)
	require.NoError(t, err)
	require.Equal(t, secretValue, string(v))
	require.Equal(t, []string{"vault.invalid:8200"}, auth.addrs())
}

func TestNamespaceHeader(t *testing.T) {
	for _, ns := range []string{"team-a", "team-a/sub", ""} {
		t.Run(ns, func(t *testing.T) {
			f := newFake()
			p, _ := memProvider(f)
			st := jwtStore()
			st.Namespace = ns
			_, err := p.Fetch(t.Context(), st, refMain, &fakeAuth{material: material})
			require.NoError(t, err)
			for _, r := range f.requests() {
				if ns == "" {
					require.NotContains(t, r.header, "X-Vault-Namespace")
					continue
				}
				require.Equal(t, ns, r.header.Get("X-Vault-Namespace"))
			}
		})
	}
}

// TestStoreConfigRevalidated: the provider checks the address, namespace,
// auth config and reference again before it builds a request (Ruling G3).
func TestStoreConfigRevalidated(t *testing.T) {
	ref := func(fn func(r *secrets.Ref)) secrets.Ref { r := refMain; fn(&r); return r }
	for _, tc := range []struct {
		name  string
		store func(s *secrets.Store)
		ref   secrets.Ref
		want  error
	}{
		{"namespace dot-dot", func(s *secrets.Store) { s.Namespace = "../x" }, refMain, secrets.ErrUnavailable},
		{"namespace leading slash", func(s *secrets.Store) { s.Namespace = "/team" }, refMain, secrets.ErrUnavailable},
		{"namespace empty segment", func(s *secrets.Store) { s.Namespace = "a//b" }, refMain, secrets.ErrUnavailable},
		{"namespace too long", func(s *secrets.Store) { s.Namespace = strings.Repeat("a/", 128) + "a" }, refMain, secrets.ErrUnavailable},
		{"auth mount with slash", func(s *secrets.Store) { s.AuthConfig["mount"] = "a/b" }, refMain, secrets.ErrUnavailable},
		{"auth mount dot-dot", func(s *secrets.Store) { s.AuthConfig["mount"] = ".." }, refMain, secrets.ErrUnavailable},
		{"unknown method", func(s *secrets.Store) { s.AuthMethod = "ldap" }, refMain, secrets.ErrUnavailable},
		{"unix address", func(s *secrets.Store) { s.Address = "unix:///run/vault.sock" }, refMain, secrets.ErrUnavailable},
		{"userinfo", func(s *secrets.Store) { s.Address = "http://u:p@vault.test" }, refMain, secrets.ErrUnavailable},
		{"other scheme", func(s *secrets.Store) { s.Address = "ftp://vault.test" }, refMain, secrets.ErrUnavailable},
		{"ref mount with slash", func(*secrets.Store) {}, ref(func(r *secrets.Ref) { r.Mount = "secret/data" }), secrets.ErrNotFound},
		{"ref path dot-dot", func(*secrets.Store) {}, ref(func(r *secrets.Ref) { r.Path = "../sys/x" }), secrets.ErrNotFound},
		{"ref empty key", func(*secrets.Store) {}, ref(func(r *secrets.Ref) { r.Key = "" }), secrets.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, rt := memProvider(newFake())
			st := jwtStore()
			tc.store(&st)
			auth := &fakeAuth{material: material}
			_, err := p.Fetch(t.Context(), st, tc.ref, auth)
			require.ErrorIs(t, err, tc.want)
			require.Empty(t, rt.hosts, "no request was sent")
			require.Zero(t, auth.calls.Load(), "no login material was asked for")
		})
	}
}

func TestLoginMaterialNeverInErrors(t *testing.T) {
	for _, key := range []string{"PUT /v1/auth/jwt/login", "GET /v1/secret/data/app/db"} {
		for _, code := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusInternalServerError} {
			f := newFake()
			f.on[key] = echo(code)
			p, _ := memProvider(f)
			_, err := p.Fetch(t.Context(), jwtStore(), refMain, &fakeAuth{material: material})
			require.Error(t, err)
			noLeak(t, err)
		}
	}
	p, _ := memProvider(newFake())
	_, err := p.Fetch(t.Context(), jwtStore(), refMain, &fakeAuth{err: errors.New("tunnel: " + material)})
	require.ErrorIs(t, err, secrets.ErrUnavailable)
	noLeak(t, err)
}

func TestFetchErrorMapping(t *testing.T) {
	const read = "GET /v1/secret/data/app/db"
	kv := func(data any) func(*fakeVault, *fakeAuth, *memRT) {
		return func(f *fakeVault, _ *fakeAuth, _ *memRT) { f.kv["/v1/secret/data/app/db"] = data }
	}
	on := func(key string, h http.HandlerFunc) func(*fakeVault, *fakeAuth, *memRT) {
		return func(f *fakeVault, _ *fakeAuth, _ *memRT) { f.on[key] = h }
	}
	for _, tc := range []struct {
		name  string
		setup func(*fakeVault, *fakeAuth, *memRT)
		want  error
	}{
		{"404", kv(nil), secrets.ErrNotFound},
		{"missing key", kv(map[string]any{"data": map[string]any{"user": "u"}}), secrets.ErrNotFound},
		{"not a string", kv(map[string]any{"data": map[string]any{"password": 42}}), secrets.ErrNotFound},
		{"deleted version", kv(map[string]any{"data": nil, "metadata": map[string]any{"deletion_time": "2026-01-01T00:00:00Z"}}), secrets.ErrNotFound},
		{"500", on(read, echo(http.StatusInternalServerError)), secrets.ErrUnavailable},
		{"502", on(read, echo(http.StatusBadGateway)), secrets.ErrUnavailable},
		{"503 sealed", on(read, echo(http.StatusServiceUnavailable)), secrets.ErrUnavailable},
		{"408 on the read", on(read, echo(http.StatusRequestTimeout)), secrets.ErrUnavailable},
		{"429", on(read, echo(http.StatusTooManyRequests)), secrets.ErrUnavailable},
		{"answer over 1 MiB", kv(map[string]any{"data": map[string]any{"password": strings.Repeat("a", maxAnswer)}}), secrets.ErrNotFound},
		{"error answer over 1 MiB", on(read, func(w http.ResponseWriter, _ *http.Request) {
			reply(w, http.StatusInternalServerError, strings.Repeat("a", maxAnswer))
		}), secrets.ErrNotFound},
		{"not json", on(read, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>" + secretValue)) }), secrets.ErrUnavailable},
		{"connection refused", func(_ *fakeVault, _ *fakeAuth, rt *memRT) { delete(rt.by, "vault.test") }, secrets.ErrUnavailable},
		{"auth error", func(_ *fakeVault, a *fakeAuth, _ *memRT) { a.err = errors.New("no tunnel") }, secrets.ErrUnavailable},
		{"no material", func(_ *fakeVault, a *fakeAuth, _ *memRT) { a.material = "" }, secrets.ErrUnavailable},
		{"login 400", on("PUT /v1/auth/jwt/login", echo(http.StatusBadRequest)), secrets.ErrUnavailable},
		{"login 403", on("PUT /v1/auth/jwt/login", echo(http.StatusForbidden)), secrets.ErrUnavailable},
		{"login without auth", on("PUT /v1/auth/jwt/login", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, map[string]any{"auth": nil}) }), secrets.ErrUnavailable},
		{"login empty token", on("PUT /v1/auth/jwt/login", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, http.StatusOK, map[string]any{"auth": map[string]any{"client_token": ""}})
		}), secrets.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			p, rt := memProvider(f)
			auth := &fakeAuth{material: material}
			tc.setup(f, auth, rt)
			_, err := p.Fetch(t.Context(), jwtStore(), refMain, auth)
			require.ErrorIs(t, err, tc.want)
			noLeak(t, err)
		})
	}
}
