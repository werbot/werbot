package vault

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dockertest"
	"github.com/werbot/werbot/sdk/secrets"
)

// Base URLs of the stand of deploy/e2e/vault.yaml (make e2e-vault); an empty
// one skips that server's subtests.
var (
	openbaoAddr = flag.String("openbao", "", "OpenBao base URL of the stand, e.g. http://127.0.0.1:18200")
	vaultAddr   = flag.String("vault", "", "Vault base URL of the stand, e.g. http://127.0.0.1:18201")
	vaultHost   = flag.String("vault-host", "host.docker.internal", "host name the stand reaches the test's JWKS and TokenReview fakes at")
)

// Values the stand is configured with (test only).
const (
	issuer = "werbot-test"
	saUser = "system:serviceaccount:werbot:gateway"
	saUID  = "0b6c5a43-5b2f-4f6b-9d1e-0c8f1a2b3c4d"
	policy = `path "secret/data/*" { capabilities = ["read"] }
path "kv1/*" { capabilities = ["read"] }
path "notkv/*" { capabilities = ["read"] }
path "sys/internal/ui/mounts/*" { capabilities = ["read"] }`
)

var pool = uuid.New() // the werbot_pool claim the jwt role is bound to

type obj = map[string]any

// stand is one configured server: OpenBao or Vault.
type stand struct {
	name, addr               string
	roleID, secretID, token  string // approle; a token with the werbot-read policy
	jwt                      func() (string, error)
	saToken, kubernetesCAPEM string
}

var (
	standsMu sync.Mutex
	stands   = map[string]*stand{}
)

// eachStand runs fn per server in parallel; a server without its flag is skipped.
func eachStand(t *testing.T, fn func(t *testing.T, s *stand)) {
	for name, addr := range map[string]string{"openbao": *openbaoAddr, "vault": *vaultAddr} {
		t.Run(name, func(t *testing.T) {
			if addr == "" {
				t.Skipf("no -%s: run make e2e-vault", name)
			}
			t.Parallel()
			fn(t, func() *stand {
				standsMu.Lock()
				defer standsMu.Unlock()
				if stands[name] == nil {
					stands[name] = setup(t, name, addr)
				}
				return stands[name]
			}())
		})
	}
}

// setup configures a dev server once per test binary: KV v1 kv1, transit notkv, KV v2 denied
// (outside the policy), the policy werbot-read, jwt, kubernetes and approle role gw, a token.
func setup(t *testing.T, name, addr string) *stand {
	s := &stand{name: name, addr: addr}
	url := s.callbacks(t)
	policies := []string{"werbot-read"}
	for _, st := range []struct {
		path string
		body obj
	}{
		{"sys/mounts/kv1", obj{"type": "kv", "options": obj{"version": "1"}}},
		{"sys/mounts/notkv", obj{"type": "transit"}},
		{"notkv/keys/k", nil},
		{"sys/mounts/denied", obj{"type": "kv", "options": obj{"version": "2"}}},
		{"sys/policies/acl/werbot-read", obj{"policy": policy}},
		{"sys/auth/jwt", obj{"type": "jwt"}},
		{"auth/jwt/config", obj{"jwks_url": url + "/oauth/keys", "bound_issuer": issuer}},
		{"auth/jwt/role/gw", obj{
			"role_type": "jwt", "bound_audiences": []string{"vault"}, "user_claim": "sub", "bound_claims": obj{"werbot_pool": pool.String()},
			"token_policies": policies, "token_ttl": "4s", "token_max_ttl": "12s",
		}},
		{"sys/auth/kubernetes", obj{"type": "kubernetes"}},
		{"auth/kubernetes/config", obj{"kubernetes_host": url, "kubernetes_ca_cert": s.kubernetesCAPEM, "disable_local_ca_jwt": true}},
		{"auth/kubernetes/role/gw", obj{"bound_service_account_names": []string{"gateway"}, "bound_service_account_namespaces": []string{"werbot"}, "token_policies": policies, "token_ttl": "1h"}},
		{"sys/auth/approle", obj{"type": "approle"}},
		{"auth/approle/role/gw", obj{"secret_id_num_uses": 0, "token_policies": policies, "token_ttl": "1h"}},
	} {
		s.root(t, "", http.MethodPost, st.path, st.body)
	}
	s.roleID, _ = s.root(t, "", http.MethodGet, "auth/approle/role/gw/role-id", nil)["role_id"].(string)
	s.secretID, _ = s.root(t, "", http.MethodPost, "auth/approle/role/gw/secret-id", nil)["secret_id"].(string)
	s.token, _ = s.root(t, "", http.MethodPost, "auth/token/create", obj{"policies": policies, "ttl": "1h"})["client_token"].(string)
	return s
}

// root calls the server as root in namespace ns ("" is the root one) and returns the answer's auth,
// else its data. Enabling a path already in use counts as done: a rerun on the same stand works.
func (s *stand) root(t *testing.T, ns, method, path string, body obj) obj {
	t.Helper()
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, s.addr+"/v1/"+path, in)
	require.NoError(t, err)
	req.Header.Set("X-Vault-Token", "root")
	if ns != "" {
		req.Header.Set("X-Vault-Namespace", ns)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	var out struct {
		Data, Auth obj
		Errors     []string
	}
	_ = json.NewDecoder(res.Body).Decode(&out) // a 204 has no body
	inUse := slices.ContainsFunc(out.Errors, func(e string) bool { return strings.Contains(e, "already in use") })
	require.True(t, res.StatusCode < 300 || inUse, "%s %s %s: status %d %q", s.name, method, path, res.StatusCode, out.Errors)
	if out.Auth != nil {
		return out.Auth
	}
	return out.Data
}

// login returns a store without kv_mounts (versions detected) and an Auth with the method's material.
func (s *stand) login(method string) (secrets.Store, *countAuth) {
	st := secrets.Store{ID: uuid.New(), Name: "main", Kind: "vault", Address: s.addr, AuthMethod: method, AuthConfig: map[string]string{"role": "gw"}}
	switch method {
	case "approle":
		st.AuthConfig = map[string]string{"role_id": s.roleID}
	case "token":
		st.AuthConfig = nil
	}
	return st, map[string]*countAuth{"jwt": {fn: s.jwt}, "kubernetes": {material: s.saToken}, "approle": {material: s.secretID}, "token": {material: s.token}}[method]
}

// countAuth hands out material (or a fresh one from fn) and counts the logins; last is the
// material of the last login, which no provider error may carry.
type countAuth struct {
	secrets.Implemented
	material string
	fn       func() (string, error)
	n        atomic.Int32
	last     atomic.Value
}

func (a *countAuth) Login(context.Context, secrets.Store) (string, time.Duration, error) {
	a.n.Add(1)
	m, err := a.material, error(nil)
	if a.fn != nil {
		m, err = a.fn()
	}
	a.last.Store(m)
	return m, time.Minute, err
}

// callbacks starts the stand's host side and returns its URL: the JWKS of a test ES256 key at
// /oauth/keys (jwt) and a TokenReview API accepting only s.saToken (kubernetes). It listens only
// once a stand flag is set (Ruling G14), on an address that only this host and its containers
// reach (dockertest.HostGateway); the stand calls it through -vault-host.
func (s *stand) callbacks(t *testing.T) string {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	sign := func(claims obj) (string, error) { // no t: s.jwt outlives this test
		sig, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", issuer))
		if err != nil {
			return "", err
		}
		return jwt.Signed(sig).Claims(claims).Serialize()
	}
	s.jwt = func() (string, error) { // the shape of the server's workload JWT
		now := time.Now()
		return sign(obj{
			"iss": issuer, "sub": "gateway:" + pool.String() + "/" + uuid.NewString(), "aud": "vault",
			"werbot_pool": pool.String(), "werbot_org": uuid.NewString(),
			"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(), "jti": uuid.Must(uuid.NewV7()).String(),
		})
	}
	// a throwaway service account JWT: the kubernetes method parses it before the review (Ruling R12)
	s.saToken, err = sign(obj{
		"iss": "kubernetes/serviceaccount", "sub": saUser,
		"kubernetes.io/serviceaccount/namespace":            "werbot",
		"kubernetes.io/serviceaccount/service-account.name": "gateway",
		"kubernetes.io/serviceaccount/service-account.uid":  saUID,
	})
	require.NoError(t, err)
	// OpenBao wants a kubernetes_ca_cert with disable_local_ca_jwt; the fake API is plain http
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: issuer}, NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	require.NoError(t, err)
	s.kubernetesCAPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))

	host, err := dockertest.HostGateway(t.Context())
	require.NoError(t, err)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(host, "0"))
	require.NoError(t, err)
	srv := &httptest.Server{Listener: ln, Config: &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/oauth/keys":
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: key.Public(), KeyID: issuer, Algorithm: "ES256", Use: "sig"}}})
		case r.Method == http.MethodPost && r.URL.Path == "/apis/authentication.k8s.io/v1/tokenreviews":
			var in struct{ Spec struct{ Token string } }
			_ = json.NewDecoder(r.Body).Decode(&in)
			status := obj{"authenticated": in.Spec.Token == s.saToken, "user": obj{"username": saUser, "uid": saUID}}
			_ = json.NewEncoder(w).Encode(obj{"apiVersion": "authentication.k8s.io/v1", "kind": "TokenReview", "status": status})
		default:
			http.NotFound(w, r)
		}
	})}}
	srv.Start()
	return fmt.Sprintf("http://%s:%d", *vaultHost, ln.Addr().(*net.TCPAddr).Port)
}

// recRT records the paths it sends: proof that a request never reached the server.
type recRT struct {
	http.Transport // one per recRT; newProvider closes its idle connections
	mu             sync.Mutex
	paths          []string
}

func (r *recRT) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.paths = append(r.paths, req.URL.Path)
	r.mu.Unlock()
	return r.Transport.RoundTrip(req)
}

func (r *recRT) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.paths)
}

// newProvider forgets its stores (stops watchers) at the end of t; rt nil uses the network.
func newProvider(t *testing.T, rt http.RoundTripper) *Provider {
	p := New()
	p.rt = rt
	t.Cleanup(func() {
		if c, ok := rt.(interface{ CloseIdleConnections() }); ok {
			defer c.CloseIdleConnections()
		}
		p.mu.Lock()
		ids := slices.Collect(maps.Keys(p.entries))
		p.mu.Unlock()
		for _, id := range ids {
			p.Forget(id)
		}
	})
	return p
}

// fetch reads ref (vault://main/…) through p; an error must not carry the
// login material or one of values.
func fetch(t *testing.T, p *Provider, st secrets.Store, a *countAuth, ref string, values ...string) ([]byte, error) {
	t.Helper()
	r, err := secrets.ParseRef("vault://main/" + ref)
	require.NoError(t, err)
	v, err := p.Fetch(t.Context(), st, r, a)
	if err != nil {
		m, _ := a.last.Load().(string)
		for _, s := range append(values, m) {
			if s != "" && strings.Contains(err.Error(), s) {
				t.Fatal("a provider error carries login material or a value")
			}
		}
	}
	return v, err
}
