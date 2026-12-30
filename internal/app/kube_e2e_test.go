package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
)

var protocols = map[bool]string{true: "WebSocket", false: "SPDY"}

// Every kubectl of the stand does through the https front, and the oldest and
// the newest through werbot connect, what people do with a cluster, over
// WebSocket and over SPDY. Then what ends, masks and retries.
func TestKubeE2EKubectlMatrix(t *testing.T) {
	k := startKind(t)
	ends := []kubectlBin{k.kubectls[0], k.kubectls[len(k.kubectls)-1]}
	for _, bin := range k.kubectls {
		for _, websocket := range []bool{true, false} {
			t.Run(bin.version+"/front/"+protocols[websocket], func(t *testing.T) {
				since := k.now(t)
				kc := k.login(t, "prod")
				kc.kubectlBin, kc.websocket = bin, websocket
				require.Equal(t, k.whoami(t, kc), k.parent(t, k.prod).String(), "the cluster knows the session")
				k.everyday(t, kc, since)
			})
		}
	}
	for _, bin := range ends {
		for _, websocket := range []bool{true, false} {
			t.Run(bin.version+"/werbot connect/"+protocols[websocket], func(t *testing.T) {
				since := k.now(t)
				kc, _ := k.connect(t)
				kc.kubectlBin, kc.websocket = bin, websocket
				k.whoami(t, kc)
				k.everyday(t, kc, since)
			})
		}
	}
	t.Run("cp --retries", k.copyRetries)
	t.Run("masking", k.masking)
	t.Run("log content types", k.logTypes)
	t.Run("the connection of werbot connect drops", k.connectDrops)
	t.Run("terminate", func(t *testing.T) { k.terminated(t, ends) })
	t.Run("revoke of the access", func(t *testing.T) { k.accessRevoked(t, ends[1]) })
	t.Run("revoke of the token", func(t *testing.T) { k.tokenRevoked(t, ends[1]) }) // last: it signs alice's CLI out
}

// everyday runs the operations of the matrix with kc and checks what the
// sessions since then recorded of them, over the protocol of kc.
func (k *kindStack) everyday(t *testing.T, kc kubectl, since time.Time) {
	t.Helper()
	k.reads(t, kc)
	k.commands(t, kc)
	t.Run("cp of a tree both ways", func(t *testing.T) { k.copyTree(t, kc) })
	t.Run("port-forward", func(t *testing.T) { k.forward(t, kc) })
	t.Run("recorded", func(t *testing.T) {
		method := map[bool]string{true: http.MethodGet, false: http.MethodPost}[kc.websocket]
		var commands, execs, forwards []string
		for _, sid := range k.endRoots(t, since) {
			for _, child := range k.childrenOf(t, sid) {
				commands = append(commands, child.GetCommand())
			}
			execs = append(execs, k.methods(t, sid, "exec")...)
			forwards = append(forwards, k.methods(t, sid, "portforward")...)
		}
		assert.Subset(t, commands, []string{"echo ok", "cat", "sh -c 'echo out; echo err >&2; exit 7'"}, "child sessions in the API")
		require.NotEmpty(t, execs)
		require.NotEmpty(t, forwards)
		for _, m := range append(execs, forwards...) {
			require.Equal(t, method, m, "kubectl used the protocol of this run")
		}
	})
}

// sizes is the terminal size queue of an executor.
type sizes chan remotecommand.TerminalSize

func (s sizes) Next() *remotecommand.TerminalSize {
	size, ok := <-s
	if !ok {
		return nil
	}
	return &size
}

// A terminal in a real pod through the https front: its output, a resize that
// the pod sees and the recording keeps, and the exit code of the session.
func TestKubeE2ETTYExec(t *testing.T) {
	k := startKind(t)
	cfg, err := clientcmd.BuildConfigFromFlags("", k.login(t, "prod").config)
	require.NoError(t, err)
	q := url.Values{"command": {"sh"}, "container": {"web"}, "stdin": {"true"}, "stdout": {"true"}, "tty": {"true"}}
	u, err := url.Parse(cfg.Host + "/api/v1/namespaces/" + kindNamespace + "/pods/web/exec?" + q.Encode())
	require.NoError(t, err)
	for _, protocol := range protocols {
		t.Run(protocol, func(t *testing.T) {
			var x remotecommand.Executor
			if protocol == "SPDY" {
				x, err = remotecommand.NewSPDYExecutor(cfg, http.MethodPost, u)
			} else {
				x, err = remotecommand.NewWebSocketExecutor(cfg, http.MethodGet, u.String())
			}
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			stdin, typed := io.Pipe()
			defer typed.Close() //nolint:errcheck // a pipe
			var out syncBuffer
			queue, done := make(sizes, 2), make(chan error, 1)
			defer close(queue)
			go func() {
				done <- x.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: &out, Tty: true, TerminalSizeQueue: queue})
			}()
			for _, size := range []struct {
				remotecommand.TerminalSize
				stty string
			}{{remotecommand.TerminalSize{Width: 120, Height: 40}, "40 120"}, {remotecommand.TerminalSize{Width: 100, Height: 30}, "30 100"}} {
				queue <- size.TerminalSize
				require.Eventually(t, func() bool {
					_, err := io.WriteString(typed, "stty size\n")
					return err == nil && strings.Contains(out.String(), size.stty)
				}, 20*time.Second, 200*time.Millisecond, "the pod has the size %s", size.stty)
			}
			_, err = io.WriteString(typed, "exit 5\n")
			require.NoError(t, err)
			select {
			case err := <-done:
				require.Equal(t, 5, execCode(err), "%v", err)
			case <-ctx.Done():
				t.Fatal("the terminal goes on")
			}
			c := k.child(t, true)
			assert.Equal(t, "terminal", c.kind)
			assert.Equal(t, 5, c.exit, "session.exit_code")
			cast := k.recorded(t, c.id.String()+".cast")
			assert.Contains(t, cast, "40 120")
			for _, size := range []string{"120x40", "100x30"} {
				assert.Regexp(t, regexp.MustCompile(`"r",\s*"`+size+`"`), cast, "the resize in the recording")
			}
		})
	}
}

// The audit of the API server itself names alice behind a command and the
// child session of it, over WebSocket and over SPDY.
func TestKubeE2ENativeAudit(t *testing.T) {
	k := startKind(t)
	kc := k.login(t, "prod")
	for _, websocket := range []bool{true, false} {
		t.Run(protocols[websocket], func(t *testing.T) {
			kc.websocket = websocket
			k.audited(t, kc)
		})
	}
}

// audited runs a command with kc and finds it in the audit of the API server.
func (k *kindStack) audited(t *testing.T, kc kubectl) {
	t.Helper()
	marker := "audit-" + uuid.NewString()
	kc.ok(t, "exec", "web", "--", "echo", marker)
	child := k.child(t, true).id.String()
	type user struct {
		Username string
		Groups   []string
		Extra    map[string][]string
	}
	var event struct {
		User             user
		ImpersonatedUser user
		ObjectRef        struct{ Resource, Subresource, Name, Namespace string }
		RequestURI       string
	}
	require.Eventually(t, func() bool {
		out, err := sh(t, "docker", "exec", k.node, "grep", "-m1", child, "/var/log/kubernetes/audit.log")
		return err == nil && json.Unmarshal([]byte(out), &event) == nil
	}, time.Minute, time.Second, "the audit of the API server has the child session")
	assert.Equal(t, "werbot:alice", event.ImpersonatedUser.Username)
	assert.Contains(t, event.ImpersonatedUser.Groups, "e2e-users")
	assert.Equal(t, []string{child}, event.ImpersonatedUser.Extra["werbot.io/session"])
	assert.Equal(t, "system:serviceaccount:"+k.ns+":"+kindRelease, event.User.Username, "the gateway signed in as itself")
	assert.Equal(t, "pods/web/exec", event.ObjectRef.Resource+"/"+event.ObjectRef.Name+"/"+event.ObjectRef.Subresource)
	assert.Contains(t, event.RequestURI, marker)
}
