package kubeproxy_test

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

const execPath = podsPath + "/web/exec"

// protocols are the ways a client-go executor, the one of kubectl, speaks.
var protocols = map[string]func(cfg *rest.Config, u *url.URL) (remotecommand.Executor, error){
	"WebSocket v5": func(cfg *rest.Config, u *url.URL) (remotecommand.Executor, error) {
		return remotecommand.NewWebSocketExecutor(cfg, http.MethodGet, u.String())
	},
	"WebSocket v4": func(cfg *rest.Config, u *url.URL) (remotecommand.Executor, error) {
		return remotecommand.NewWebSocketExecutorForProtocols(cfg, http.MethodGet, u.String(), "v4.channel.k8s.io")
	},
	"SPDY": func(cfg *rest.Config, u *url.URL) (remotecommand.Executor, error) {
		return remotecommand.NewSPDYExecutor(cfg, http.MethodPost, u)
	},
}

// target is where an executor goes.
type target struct {
	url string
	cfg rest.Config
}

// direct is e's API server itself, without the gateway.
func (e *env) direct() target {
	return target{e.api.URL.String(), rest.Config{BearerToken: string(e.session.Secret.Values()[0]), Proxy: noProxy,
		TLSClientConfig: rest.TLSClientConfig{CAData: []byte(e.api.CA.PEM)}}}
}

func noProxy(*http.Request) (*url.URL, error) { return nil, nil }

// cluster is the cluster of e.
func (e *env) cluster(t testing.TB) *kubeproxy.Cluster {
	t.Helper()
	c, err := kubeproxy.NewCluster(e.cfg, kubeproxy.Access{Secret: e.session.Secret, Dial: e.session.Dial, PodIdentity: true})
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return c
}

// relay is a gateway that joins its two halves and records nothing.
func (e *env) relay(t testing.TB) target {
	t.Helper()
	c := e.cluster(t)
	id, err := kubeproxy.NewIdentity(e.session, e.cfg)
	require.NoError(t, err)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, ctx, err := kubeproxy.AcceptStreams(w, r, kubeproxy.StreamOptionsOf(r.URL.Query()))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.Finish(c.Exec(ctx, kubeproxy.ExecCall{Path: r.URL.Path, Query: r.URL.Query(), As: id}, s.Streams))
	}))
	t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	return target{srv.URL, rest.Config{Proxy: noProxy, TLSClientConfig: rest.TLSClientConfig{CAData: ca}}}
}

// exec runs args with the executor of protocol.
func (g target) exec(t testing.TB, protocol string, o remotecommand.StreamOptions, args ...string) error {
	t.Helper()
	q := url.Values{"command": args}
	for name, on := range map[string]bool{"stdin": o.Stdin != nil, "stdout": o.Stdout != nil, "stderr": o.Stderr != nil, "tty": o.Tty} {
		if on {
			q.Set(name, "true")
		}
	}
	u, err := url.Parse(g.url + execPath + "?" + q.Encode())
	require.NoError(t, err)
	x, err := protocols[protocol](&g.cfg, u)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	return x.StreamWithContext(ctx, o)
}

// shell is the container: a few commands.
func shell(ctx context.Context, c *kubetest.Command) error {
	return commands[c.Args[0]](ctx, c)
}

var commands = map[string]func(ctx context.Context, c *kubetest.Command) error{
	"echo": func(_ context.Context, c *kubetest.Command) error {
		_, err := fmt.Fprintln(c.Stdout, strings.Join(c.Args[1:], " "))
		if c.Stderr != nil {
			_, err = fmt.Fprintln(c.Stderr, "warning")
		}
		return err
	},
	"cat":  func(_ context.Context, c *kubetest.Command) error { _, err := io.Copy(c.Stdout, c.Stdin); return err },
	"line": func(_ context.Context, c *kubetest.Command) error { echo(c, 3); return nil },
	"big":  func(_ context.Context, c *kubetest.Command) error { return write(c, bigSize) },
	"tail": func(_ context.Context, c *kubetest.Command) error { return write(c, tailSize) }, // fits the buffers of the kernel
	"size": func(_ context.Context, c *kubetest.Command) error {
		for s := range c.Resize {
			_, _ = fmt.Fprintf(c.Stdout, "%dx%d\n", s.Width, s.Height)
			if s.Height == 40 {
				return nil
			}
		}
		return errors.New("no size came")
	},
	"exit": func(context.Context, *kubetest.Command) error { return &kubeproxy.ExitError{Code: 3} },
	"none": func(context.Context, *kubetest.Command) error {
		return &kubeproxy.StatusError{Code: 500, Reason: "InternalError", Message: "no such command"}
	},
}

// echo gives n bytes of the input back.
func echo(c *kubetest.Command, n int) {
	b := make([]byte, n)
	if _, err := io.ReadFull(c.Stdin, b); err == nil {
		_, _ = c.Stdout.Write(b)
	}
}

// write gives n bytes in the pieces of a container runtime.
func write(c *kubetest.Command, n int) error {
	_, err := io.CopyN(struct{ io.Writer }{c.Stdout}, endless{}, int64(n))
	return err
}

const (
	bigSize  = 3 << 20
	tailSize = 64 << 10
)

// newShell is an env whose pod runs shell.
func newShell(t testing.TB) *env {
	t.Helper()
	noNewGoroutines(t)
	return newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: kubetest.Exec(shell)}})
}

// clientPings are those of the WebSocket executor of client-go, which find a connection
// that was cut only at the next, up to 5 s later.
var clientPings = goleak.IgnoreTopFunction("k8s.io/client-go/tools/remotecommand.(*heartbeat).start")

// noNewGoroutines fails t when a goroutine started after this call is left once
// the servers of t are closed. The SPDY executor of client-go keeps one for a second
// after the close of its connection failed.
func noNewGoroutines(t testing.TB) {
	t.Helper()
	before := goleak.IgnoreCurrent()
	t.Cleanup(func() {
		var left error
		for range 10 { // each looks for half a second
			if left = goleak.Find(before, clientPings); left == nil {
				return
			}
		}
		t.Error(left)
	})
}
