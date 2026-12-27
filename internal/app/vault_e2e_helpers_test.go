package app

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sshtest"
	"github.com/werbot/werbot/internal/platform/dockertest"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// The OpenBao of the stand of deploy/e2e/vault.yaml (make e2e-vault); empty
// skips the TestE2EVault tests. -vault-host is how the stand reaches the
// test's JWKS forwarder on the host.
var (
	openbaoAddr = flag.String("openbao", "", "OpenBao base URL of the vault stand, e.g. http://127.0.0.1:18200")
	vaultHost   = flag.String("vault-host", "host.docker.internal", "host name the vault stand reaches the test's JWKS forwarder at")
)

// vaultStack is the e2e stack with OpenBao set up for its pool: a jwt auth
// mount of its own that trusts the server's /oauth/keys (through the
// forwarder) and issuer, the role gw bound to the pool, and a KV v2 secret
// at secret/<path> whose key password holds marker.
type vaultStack struct {
	*stack
	hc     *http.Client
	bao    string                 // OpenBao base URL
	mount  string                 // the jwt auth mount of this stack
	path   string                 // the KV v2 path of this stack under the mount secret
	marker string                 // the target password; it must not leak
	keys   atomic.Pointer[[]byte] // the JWKS the forwarder serves; nil: the server's
}

func startVaultStack(t *testing.T) *vaultStack {
	t.Helper()
	if *openbaoAddr == "" {
		t.Skip("no -openbao: run make e2e-vault")
	}
	s, hc := startStackEnv(t, nil)
	id := strings.ToLower(rand.Text()[:12])
	v := &vaultStack{stack: s, hc: hc, bao: *openbaoAddr, mount: "jwt-e2e-" + id, path: "e2e-" + id + "/target",
		marker: "vault-e2e-" + strings.ToLower(rand.Text())}
	v.root(t, "sys/auth/"+v.mount, map[string]any{"type": "jwt"})
	v.root(t, "auth/"+v.mount+"/config", map[string]any{"jwks_url": v.forwardJWKS(t) + "/oauth/keys", "bound_issuer": v.url})
	v.root(t, "sys/policies/acl/werbot-e2e", map[string]any{"policy": `path "secret/data/e2e-*" { capabilities = ["read"] }`})
	v.root(t, "auth/"+v.mount+"/role/gw", map[string]any{
		"role_type": "jwt", "bound_audiences": []string{"vault"}, "user_claim": "sub",
		"bound_claims": map[string]any{"werbot_pool": v.gatewayID.String()}, "token_policies": []string{"werbot-e2e"}, "token_ttl": "1h",
	})
	v.root(t, "secret/data/"+v.path, map[string]any{"data": map[string]any{"password": v.marker}})
	return v
}

// root writes body to path of OpenBao as root; the answer must be a success.
func (v *vaultStack) root(t *testing.T, path string, body any) {
	t.Helper()
	b, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, v.bao+"/v1/"+path, bytes.NewReader(b))
	require.NoError(t, err)
	req.Header.Set("X-Vault-Token", "root")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	out, _ := io.ReadAll(res.Body)
	require.Less(t, res.StatusCode, 300, "%s: %s", path, out)
}

// foreignKeys is the JWKS at url with a new public key under every key ID.
func foreignKeys(t *testing.T, url string) []byte {
	t.Helper()
	_, _, body := httpGet(t, url)
	var set jose.JSONWebKeySet
	require.NoError(t, json.Unmarshal([]byte(body), &set))
	require.NotEmpty(t, set.Keys)
	for i := range set.Keys {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		set.Keys[i].Key = key.Public()
	}
	b, err := json.Marshal(set)
	require.NoError(t, err)
	return b
}

// forwardJWKS serves the server's GET /oauth/keys, or v.keys in its place, and
// nothing else, to the stand, on an address that only this host and its
// containers reach (dockertest.HostGateway), only with -openbao (Ruling G14);
// it returns its URL through -vault-host.
func (v *vaultStack) forwardJWKS(t *testing.T) string {
	t.Helper()
	host, err := dockertest.HostGateway(t.Context())
	require.NoError(t, err)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(host, "0"))
	require.NoError(t, err)
	srv := &httptest.Server{Listener: ln, Config: &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/oauth/keys" {
			http.NotFound(w, r)
			return
		}
		if keys := v.keys.Load(); keys != nil {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(*keys)
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, v.url+"/oauth/keys", nil)
		if err != nil {
			http.Error(w, "bad request", http.StatusInternalServerError)
			return
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, "server unreachable", http.StatusBadGateway)
			return
		}
		defer func() { _ = res.Body.Close() }()
		w.Header().Set("Content-Type", res.Header.Get("Content-Type"))
		w.WriteHeader(res.StatusCode)
		_, _ = io.Copy(w, res.Body)
	})}}
	srv.Start()
	t.Cleanup(srv.Close)
	return fmt.Sprintf("http://%s:%d", *vaultHost, ln.Addr().(*net.TCPAddr).Port)
}

// addStore creates the store main at address (OpenBao or a proxy of it)
// for the stack's pool: jwt login on the stack's mount, KV v2 at secret.
func (v *vaultStack) addStore(t *testing.T, address string) {
	t.Helper()
	_, err := werbotv1connect.NewSecretStoreServiceClient(v.hc, v.url).CreateSecretStore(context.Background(), connect.NewRequest(
		&werbotv1.CreateSecretStoreRequest{Name: "main", Address: address, KvMounts: map[string]int32{"secret": 2}, AuthMethod: "jwt",
			AuthConfig: map[string]string{"role": "gw", "mount": v.mount}, PoolIds: []string{v.gatewayID.String()}}))
	require.NoError(t, err)
}

// ref is the reference to key of the stack's secret.
func (v *vaultStack) ref(key string) string { return "vault://main/secret/" + v.path + "#" + key }

// setRef makes the password of resource the reference to key.
func (v *vaultStack) setRef(t *testing.T, resource uuid.UUID, key string) {
	t.Helper()
	_, err := v.api.res.SetCredential(context.Background(), connect.NewRequest(&werbotv1.SetCredentialRequest{
		ResourceId: resource.String(), Kind: "password", Ref: v.ref(key)}))
	require.NoError(t, err)
}

// sshResource creates the ssh resource name, bound to alice, at a target
// whose password is the marker; its password is the reference to key.
func (v *vaultStack) sshResource(t *testing.T, name, key string) uuid.UUID {
	t.Helper()
	tg := sshtest.StartTarget(t, v.marker, nil)
	host, port := hostPort(t, tg.Addr)
	id := v.createResource(t, v.gatewayID, name, "ssh", &sshv1.Config{Host: host, Port: port, Login: "root"}, "", true)
	v.setRef(t, id, key)
	v.resourceReady(t, name)
	return id
}

// fetchAudit waits up to 20s for the one secret.fetch of session sid and
// returns its data; it checks the actor and the target.
func (v *vaultStack) fetchAudit(t *testing.T, sid, resource uuid.UUID) map[string]any {
	t.Helper()
	var raw []byte
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var actor, target string
		require.NoError(c, v.sys.QueryRow(context.Background(), `SELECT data, actor_kind, target_type || ':' || target_id FROM audit_event
			WHERE action = 'secret.fetch' AND data->>'session_id' = $1`, sid.String()).Scan(&raw, &actor, &target))
		assert.Equal(c, [2]string{"gateway", "resource:" + resource.String()}, [2]string{actor, target})
	}, 20*time.Second, 100*time.Millisecond)
	var data map[string]any
	require.NoError(t, json.Unmarshal(raw, &data))
	return data
}

// endReason is the end reason of the ended session sid.
func (v *vaultStack) endReason(t *testing.T, sid uuid.UUID) string {
	t.Helper()
	var reason string
	require.NoError(t, v.sys.QueryRow(context.Background(), "SELECT end_reason FROM session WHERE id = $1", sid).Scan(&reason))
	return reason
}

// probeNow starts the pool's second instance: its health pass runs at once
// (two instances probe every resource), so the next heartbeat reports it.
func (v *vaultStack) probeNow(t *testing.T) {
	t.Helper()
	_, _, err := v.startGateway(t, v.token)
	require.NoError(t, err)
}

// health waits up to 75s (Ruling R15) for the health of resource to be
// state with the error text want.
func (v *vaultStack) health(t *testing.T, resource uuid.UUID, state werbotv1.ResourceHealth_State, want string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		res, err := v.api.res.GetResource(context.Background(), connect.NewRequest(&werbotv1.GetResourceRequest{Id: resource.String()}))
		require.NoError(c, err)
		h := res.Msg.GetResource().GetHealth()
		assert.Equal(c, state, h.GetState())
		assert.Equal(c, want, h.GetError())
	}, 75*time.Second, 500*time.Millisecond)
}

// loggedReplica runs a second server on the stack's database with its public
// URL (the issuer OpenBao trusts) and a JSON debug log, and an instance of
// the pool enrolled through it with a JSON debug log, which becomes the
// stack's SSH address. It returns both logs and the data directories of the
// server (recordings) and the instance (spool).
func (v *vaultStack) loggedReplica(t *testing.T) (serverLog, gatewayLog *syncBuffer, dirs []string) {
	t.Helper()
	serverLog, gatewayLog, dirs = &syncBuffer{}, &syncBuffer{}, []string{t.TempDir(), t.TempDir()}
	httpAddr, internal := freeAddr(t), freeAddr(t)
	getenv := env(map[string]string{
		"WERBOT_DATABASE_URL": v.pool.Config().ConnString(), "WERBOT_HTTP_ADDR": httpAddr, "WERBOT_PUBLIC_URL": v.url,
		"WERBOT_SECRET_KEY": testSecretKey, "WERBOT_GATEWAY_ADDR": freeAddr(t), "WERBOT_DATA_DIR": dirs[0],
		"WERBOT_INTERNAL_ADDR": internal, "WERBOT_INTERNAL_URL": "https://" + internal,
		"WERBOT_ENV": "development", "WERBOT_LOG_LEVEL": "debug", "WERBOT_LOG_FORMAT": "json",
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, []string{"server"}, getenv, serverLog) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(15 * time.Second):
			t.Error("the logged server did not stop within 15s")
		}
	})
	replica{api: "http://" + httpAddr}.healthy(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, runUntilUp(t, func(ctx context.Context, reg *metrics.Registry) error {
		cfg := gateway.Config{ServerURL: "http://" + httpAddr, JoinToken: v.token, DataDir: dirs[1], Name: "gw-logged",
			IdleTimeout: time.Minute, DrainTimeout: time.Second, MaxSessions: 100, Metrics: reg}
		return gateway.Serve(ctx, cfg, ln, slog.New(slog.NewJSONHandler(gatewayLog, &slog.HandlerOptions{Level: slog.LevelDebug})))
	}))
	v.gwSSH = ln.Addr().String()
	return serverLog, gatewayLog, dirs
}
