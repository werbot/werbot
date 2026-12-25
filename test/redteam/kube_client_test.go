//go:build redteam

package redteam

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/test/cluster"
)

// kubeProtocols are the protocols of kubectl exec: the old and the new one.
var kubeProtocols = []string{"SPDY", "WebSocket"}

// front is a client of kubectl for k through the https front of gw.
func (k *kube) front(t *testing.T, gw string) *rest.Config {
	t.Helper()
	b := newBrowser(t, gw)
	return frontConfig(t, gw, k.name, k.waitServed(t, b))
}

// frontConfig is a client of kubectl for the cluster name with token.
func frontConfig(t *testing.T, gw, name, token string) *rest.Config {
	t.Helper()
	addr := st.Addr(t, gw, appsPort)
	c, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: appsCA, ServerName: name + "." + appsDomain, MinVersion: tls.VersionTLS12}) //nolint:noctx // the stand on loopback
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // only its certificate counts
	chain := c.ConnectionState().VerifiedChains[0]
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: chain[len(chain)-1].Raw})
	return &rest.Config{Host: appURL(name, ""), BearerToken: token, Proxy: proxyTo(t, addr), TLSClientConfig: rest.TLSClientConfig{CAData: ca}}
}

// proxyTo is an HTTP proxy that reaches addr for every host: the executors of
// client-go take no dialer.
func proxyTo(t *testing.T, addr string) func(*http.Request) (*url.URL, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", addr)
		if err != nil {
			http.Error(w, "no connection", http.StatusBadGateway)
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

var kubeconfigLine = regexp.MustCompile(`kubectl --kubeconfig "([^"]+)"`)

// connected runs werbot connect as alice for k and is a client of its local
// port, from the kubeconfig it writes.
func (k *kube) connected(t *testing.T) *rest.Config {
	t.Helper()
	_, stdout, _ := runConnect(t, k.name, kubeconfigLine.MatchString, "TMPDIR="+t.TempDir()) // of the kubeconfig
	var file struct {
		Clusters []struct {
			Cluster struct {
				Server string
				CA     []byte `json:"certificate-authority-data"`
			}
		}
		Users []struct{ User struct{ Token string } }
	}
	raw, err := os.ReadFile(kubeconfigLine.FindStringSubmatch(stdout)[1])
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &file))
	require.True(t, len(file.Clusters) == 1 && len(file.Users) == 1, "one cluster and one user in the kubeconfig")
	return &rest.Config{Host: file.Clusters[0].Cluster.Server, BearerToken: file.Users[0].User.Token, Proxy: noProxy,
		TLSClientConfig: rest.TLSClientConfig{CAData: file.Clusters[0].Cluster.CA}}
}

func noProxy(*http.Request) (*url.URL, error) { return nil, nil }

// kubectlExec is execUntil for a command that ends on its own.
func kubectlExec(cfg *rest.Config, protocol, path string, out io.Writer, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return execUntil(ctx, cfg, protocol, path, out, args...)
}

// execUntil runs args at path, an exec or an attach, until ctx ends, with the
// executor of kubectl for protocol: "SPDY", also with a method behind it, or
// "WebSocket".
func execUntil(ctx context.Context, cfg *rest.Config, protocol, path string, out io.Writer, args ...string) error {
	u, err := url.Parse(cfg.Host + path + "?" + url.Values{"command": args, "stdout": {"true"}}.Encode())
	if err != nil {
		return err
	}
	var x remotecommand.Executor
	if name, method, _ := strings.Cut(protocol, " "); name == "SPDY" {
		x, err = remotecommand.NewSPDYExecutor(cfg, cmp.Or(method, http.MethodPost), u)
	} else {
		x, err = remotecommand.NewWebSocketExecutor(cfg, http.MethodGet, u.String())
	}
	if err != nil {
		return err
	}
	return x.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: out})
}

// execCode is the exit code err tells: 0 for none, -1 for an error without one.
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

// requireGreets runs greet in the pod and checks what kubectl gets of it.
func requireGreets(t *testing.T, cfg *rest.Config, protocol string) {
	t.Helper()
	var out strings.Builder
	err := kubectlExec(cfg, protocol, kubeWeb+"/exec", &out, "greet")
	require.Equal(t, kubeExit, execCode(err), "greet over %s: %v", protocol, err)
	require.Equal(t, kubeGreeting+"\n", out.String())
}

// running starts a command that ends only from outside or with the test; its error
// comes over the channel.
func running(t *testing.T, cfg *rest.Config, protocol, path string) <-chan error {
	t.Helper()
	var out lockedBuffer
	done := make(chan error, 1)
	go func() { done <- execUntil(t.Context(), cfg, protocol, path, &out, "wait") }()
	require.True(t, within(kubeWait, func() bool { return strings.Contains(out.String(), kubeGreeting) }), "the command runs")
	return done
}

// requireEnds requires the command behind done to end with an error within kubeWait.
func requireEnds(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		require.Error(t, err, "a command that was cut ended well")
		return err
	case <-time.After(kubeWait):
		t.Fatalf("the command goes on after %s", kubeWait)
		return nil
	}
}

// kubeRow is a row of session.
type kubeRow struct {
	parent, resource uuid.UUID // parent: uuid.Nil for a session of its own
	kind, command    string
	reason           string // "": not over
	exit             *int
	ended            bool
}

func kubeSession(t *testing.T, id uuid.UUID) (r kubeRow) {
	t.Helper()
	require.NoError(t, st.DB.QueryRow(context.Background(), `SELECT coalesce(parent_id, '00000000-0000-0000-0000-000000000000'), resource_id,
		kind, coalesce(command, ''), coalesce(end_reason, ''), exit_code, ended_at IS NOT NULL FROM session WHERE id = $1`, id).
		Scan(&r.parent, &r.resource, &r.kind, &r.command, &r.reason, &r.exit, &r.ended), "the session %s the cluster was told", id)
	return r
}

// endedChild is the child session id once it is over.
func endedChild(t *testing.T, id uuid.UUID) (r kubeRow) {
	t.Helper()
	require.True(t, within(kubeWait, func() bool { r = kubeSession(t, id); return r.ended }), "the child session %s ends", id)
	return r
}

// requireRecorded requires each of ids to be a child session of its own on k, of
// command, whose recording verifies and has the output.
func (k *kube) requireRecorded(t *testing.T, command string, ids ...uuid.UUID) {
	t.Helper()
	known := map[uuid.UUID]bool{}
	for _, id := range ids {
		require.False(t, id == uuid.Nil || known[id], "a command ran without a session of its own")
		known[id] = true
		r := endedChild(t, id)
		assert.NotEqual(t, uuid.Nil, r.parent, "the session %s of a command is a child", id)
		assert.Equal(t, k.id, r.resource)
		assert.Equal(t, command, r.command, "the command of the session %s", id)
		assert.Contains(t, []string{"exec", "terminal"}, r.kind)
		st.WaitVerified(t, id, cluster.UploadDrain)
		assert.True(t, strings.Contains(string(recording(t, id, "cast")), kubeGreeting), "the recording of %s has the output", id)
	}
}
