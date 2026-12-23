package app

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connectcli"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

const execPath = kubePods + "/web/exec"

// execStack is a kubeStack whose cluster is "pods": its pod web runs run, with file
// for the files of a copy.
type execStack struct {
	*kubeStack
	file string
	gate chan struct{} // a held command goes on with each value
}

func startKubeExec(t *testing.T) *execStack {
	t.Helper()
	k := &execStack{kubeStack: startKube(t), file: strings.Repeat(uuid.NewString()+"\n", 2000), gate: make(chan struct{})}
	k.kube = kubetest.New(t, kubetest.Options{Token: k.secret, Routes: map[string]http.HandlerFunc{kubetest.ExecPath: kubetest.Exec(k.run)}})
	k.prod = k.createResource(t, k.gatewayID, "pods", "kubernetes",
		&kubernetesv1.Config{Mode: "kubeconfig", Server: k.kube.URL.String(), CaPem: k.kube.CA.PEM}, "", true)
	_, err := k.api.res.SetCredential(context.Background(), connect.NewRequest(&werbotv1.SetCredentialRequest{ResourceId: k.prod.String(), Kind: "kubeconfig",
		Value: []byte("current-context: c\ncontexts: [{name: c, context: {user: u}}]\nusers: [{name: u, user: {token: " + k.secret + "}}]\n")}))
	require.NoError(t, err)
	return k
}

// run is what the pod does: a greeting that ends with 3, an output after the gate, the two
// ends of a copy, output without an end, or a command that ends only when its client leaves.
func (k *execStack) run(ctx context.Context, c *kubetest.Command) error {
	switch strings.Join(c.Args, " ") {
	case "greet":
		_, _ = fmt.Fprintln(c.Stdout, "hello from the pod")
		return &kubeproxy.ExitError{Code: 3}
	case "held 0", "held 3":
		<-k.gate
		_, _ = io.WriteString(c.Stdout, k.file)
		if c.Args[1] == "3" {
			return &kubeproxy.ExitError{Code: 3}
		}
		return nil
	case "tar cf - /data":
		_, err := io.WriteString(c.Stdout, k.file)
		return err
	case "tar -xmf - -C /data":
		_, err := io.Copy(io.Discard, c.Stdin)
		return err
	case "flood":
		for block := make([]byte, 32<<10); ; k.events.Add(1) {
			if _, err := c.Stdout.Write(block); err != nil {
				return err
			}
		}
	}
	_, _ = fmt.Fprintln(c.Stdout, "ready")
	<-ctx.Done()
	return ctx.Err()
}

// front is a client of the https front with a new token of alice.
func (k *execStack) front(t *testing.T) *rest.Config {
	t.Helper()
	m, err := openToken(k.cli, k.prod)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return k.list(t, m.GetToken()) == http.StatusOK }, settle, 50*time.Millisecond)
	host := strings.TrimPrefix(m.GetUrl(), "https://")
	c, err := tls.Dial("tcp", k.fronts[0], &tls.Config{RootCAs: k.roots, ServerName: host, MinVersion: tls.VersionTLS12}) //nolint:noctx // loopback
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // only its certificate counts
	chain := c.ConnectionState().VerifiedChains[0]
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: chain[len(chain)-1].Raw})
	return &rest.Config{Host: m.GetUrl(), BearerToken: m.GetToken(), Proxy: proxyTo(t, k.fronts[0]), TLSClientConfig: rest.TLSClientConfig{CAData: ca}}
}

// list is the status of the pods for token on the front.
func (k *execStack) list(t *testing.T, token string) int {
	t.Helper()
	return do(t, k.browser(t, 0, nil), http.MethodGet, "https://pods."+e2eAppsDomain+kubePods, http.Header{"Authorization": {"Bearer " + token}}).StatusCode
}

// proxyTo is an HTTP proxy that reaches front for every host: the executors of
// client-go take no dialer.
func proxyTo(t *testing.T, front string) func(*http.Request) (*url.URL, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", front)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer up.Close() //nolint:errcheck // test proxy
		c, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer c.Close() //nolint:errcheck // test proxy
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
		_, _ = io.Copy(c, up)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return http.ProxyURL(u)
}

// connected is a client of the local port of werbot connect, from the kubeconfig it
// prints.
func (k *execStack) connected(t *testing.T) *rest.Config {
	t.Helper()
	k.resourceReady(t, "pods")
	t.Setenv("TMPDIR", t.TempDir())
	sp, err := connectcli.ParseSpec(freePort(t) + ":pods")
	require.NoError(t, err)
	r := runConnect(t, connectcli.Config{Gateway: k.gwSSH, Login: "alice", Identity: k.addKeyFile(t),
		KnownHosts: filepath.Join(t.TempDir(), "known_hosts"), Specs: []connectcli.Spec{sp}})
	require.Eventually(t, func() bool { return kubeconfigLine.MatchString(r.stdout.String()) },
		settle, 10*time.Millisecond, "stderr %q", r.stderr.String())
	file, err := clientcmd.LoadFromFile(kubeconfigLine.FindStringSubmatch(r.stdout.String())[1])
	require.NoError(t, err)
	cfg, err := clientcmd.NewDefaultClientConfig(*file, &clientcmd.ConfigOverrides{}).ClientConfig()
	require.NoError(t, err)
	return cfg
}

// kubectlExec runs args in the pod with the executor of client-go for protocol.
func kubectlExec(t *testing.T, cfg *rest.Config, protocol string, o remotecommand.StreamOptions, args ...string) error {
	t.Helper()
	q := url.Values{"command": args, "container": {"app"}}
	for name, on := range map[string]bool{"stdin": o.Stdin != nil, "stdout": o.Stdout != nil, "tty": o.Tty} {
		if on {
			q.Set(name, "true")
		}
	}
	u, err := url.Parse(cfg.Host + execPath + "?" + q.Encode())
	require.NoError(t, err)
	var x remotecommand.Executor
	if protocol == "SPDY" {
		x, err = remotecommand.NewSPDYExecutor(cfg, http.MethodPost, u)
	} else {
		x, err = remotecommand.NewWebSocketExecutor(cfg, http.MethodGet, u.String())
	}
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return x.StreamWithContext(ctx, o)
}

// waiting starts a command that does not end by itself; its end comes over the channel.
func waiting(t *testing.T, cfg *rest.Config, protocol string) <-chan error {
	t.Helper()
	var out syncBuffer
	done := make(chan error, 1)
	go func() { done <- kubectlExec(t, cfg, protocol, remotecommand.StreamOptions{Stdout: &out}, "wait") }()
	require.Eventually(t, func() bool { return strings.Contains(out.String(), "ready") }, settle, 10*time.Millisecond)
	return done
}

func requireEnds(t *testing.T, done <-chan error, text string) {
	t.Helper()
	select {
	case err := <-done:
		require.ErrorContains(t, err, text)
	case <-time.After(settle):
		t.Fatal("the command goes on")
	}
}

// execCode is the code err carries: 0 for none, -1 for an error without one.
func execCode(err error) int {
	if err == nil {
		return 0
	}
	if e, ok := errors.AsType[interface {
		error
		ExitStatus() int
	}](err); ok {
		return e.ExitStatus()
	}
	return -1
}

// childSession is a row of session.
type childSession struct {
	id, parent            uuid.UUID
	kind, target, command string
	exit                  int // -1: none
	reason                string
}

// child is the newest child session on the cluster, once it is over if ended is set.
func (k *execStack) child(t *testing.T, ended bool) (c childSession) {
	t.Helper()
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		var over bool
		require.NoError(ct, k.pool.QueryRow(context.Background(), `SELECT id, parent_id, kind, target, command, coalesce(exit_code, -1),
				coalesce(end_reason, ''), ended_at IS NOT NULL
			FROM session WHERE resource_id = $1 AND parent_id IS NOT NULL ORDER BY started_at DESC LIMIT 1`, k.prod).
			Scan(&c.id, &c.parent, &c.kind, &c.target, &c.command, &c.exit, &c.reason, &over))
		assert.Equal(ct, ended, over)
	}, settle, 20*time.Millisecond)
	return c
}

// execs are the exec requests the cluster got.
func (k *execStack) execs() (out []kubetest.Seen) {
	for _, s := range k.sessionRequests() {
		if s.Path == execPath {
			out = append(out, s)
		}
	}
	return out
}

// execLine is the line of an exec in the journal of its parent.
type execLine struct {
	Kind, Command, Query, Error, SHA256 string
	Status                              int
	ReqBytes                            int64 `json:"req_bytes"`
	RespBytes                           int64 `json:"resp_bytes"`
}

// recorded is the verified recording name once its session wrote it. It reads with
// alice's client: a sign-in for each would reach the limit of the server.
func (k *execStack) recorded(t *testing.T, name string) (body string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		res := do(t, k.web, http.MethodGet, k.url+"/api/recordings/"+name, nil)
		require.Equal(c, http.StatusOK, res.StatusCode)
		assert.Equal(c, "true", res.Header.Get("X-Werbot-Recording-Verified"))
		body = res.Body
	}, 20*time.Second, 50*time.Millisecond)
	return body
}

// journal are the exec lines of the ended session sid; none of secrets is in it.
func (k *execStack) journal(t *testing.T, sid uuid.UUID, secrets ...string) (out []execLine) {
	t.Helper()
	body := k.recorded(t, sid.String()+".querylog")
	for _, secret := range secrets {
		require.False(t, strings.Contains(body, secret), "a secret reached the journal")
	}
	for l := range strings.Lines(body) {
		var line execLine
		require.NoError(t, json.Unmarshal([]byte(l), &line))
		if strings.HasSuffix(line.Command, execPath) {
			out = append(out, line)
		}
	}
	return out
}
