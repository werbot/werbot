package app

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

const (
	atOnce  = 10 * time.Second // a terminate reaches the client
	revoked = 30 * time.Second // the longest a revoked access lives
)

// long are the four things of kubectl that do not end by themselves.
type long struct{ exec, logs, watch, forward *kubeProc }

func (k *kindStack) long(t *testing.T, kc kubectl) long {
	t.Helper()
	l := long{exec: kc.start(t, "exec", "web", "--", "sh", "-c", "echo ready; sleep 300"),
		logs: kc.start(t, "logs", "-f", "web"), watch: kc.start(t, "get", "pods", "-w", "-o", "name"),
		forward: kc.start(t, "port-forward", "service/web", ":80")}
	l.forward.says(t, "Forwarding from")
	l.exec.says(t, "ready")
	l.logs.says(t, "web ready")
	l.watch.says(t, "pod/web")
	return l
}

// endWithin waits for all of l to end and checks their exit codes. None but
// that of get -w may be 0: kubectl ends a watch with 0 however its stream ends,
// also when the connection to the API server itself drops.
func (l long) endWithin(t *testing.T, since time.Time, within time.Duration) {
	t.Helper()
	for _, p := range []*kubeProc{l.exec, l.logs, l.watch, l.forward} {
		code := p.ends(t, max(0, within-time.Since(since))+time.Second)
		t.Logf("%s: exit code %d after %s, stderr %q", p.args[:2], code, time.Since(since).Round(time.Second), p.errOut.String())
		if p != l.watch {
			assert.NotZero(t, code, "%s", p.args)
		}
	}
}

// terminated: an administrator ends one command, and its kubectl ends at once
// while the session goes on; then the session, and everything in it ends.
func (k *kindStack) terminated(t *testing.T, ends []kubectlBin) {
	for _, bin := range ends {
		for _, websocket := range []bool{true, false} {
			for _, way := range []string{"front", "werbot connect"} {
				t.Run(bin.version+"/"+way+"/"+protocols[websocket], func(t *testing.T) {
					since := k.now(t)
					var kc kubectl
					if way == "front" {
						kc = k.login(t, "prod")
					} else {
						kc, _ = k.connect(t)
					}
					kc.kubectlBin, kc.websocket = bin, websocket

					one := kc.start(t, "exec", "web", "--", "sh", "-c", "echo ready; sleep 300")
					one.says(t, "ready")
					child := k.child(t, false)
					require.NoError(t, k.terminate(t, child.id, "done"))
					code := one.ends(t, atOnce)
					t.Logf("terminated command: exit code %d, stderr %q", code, one.errOut.String())
					assert.NotZero(t, code)
					assert.Contains(t, one.errOut.String(), "werbot: session closed: terminated")
					assert.Contains(t, kc.ok(t, "get", "pods", "-o", "name"), "pod/web", "the session goes on")

					all := k.long(t, kc)
					asked := time.Now()
					if way == "front" {
						require.NoError(t, k.terminate(t, k.child(t, false).parent, "done"))
					} else { // each connection of kubectl has a session of its own
						k.endRoots(t, since)
					}
					all.endWithin(t, asked, atOnce)
				})
			}
		}
	}
}

// accessRevoked: without its binding everything of kubectl ends within 30 s and
// no new request passes, through the front and through werbot connect.
func (k *kindStack) accessRevoked(t *testing.T, bin kubectlBin) {
	front := k.login(t, "prod")
	connected, _ := k.connect(t)
	front.kubectlBin, connected.kubectlBin, front.websocket, connected.websocket = bin, bin, true, true
	a, b := k.long(t, front), k.long(t, connected)
	list, err := k.api.acc.ListBindings(context.Background(), connect.NewRequest(&werbotv1.ListBindingsRequest{}))
	require.NoError(t, err)
	var deleted int
	asked := time.Now()
	for _, binding := range list.Msg.GetBindings() {
		if binding.GetResourceId() != k.prod.String() {
			continue
		}
		_, err = k.api.acc.DeleteBinding(context.Background(), connect.NewRequest(&werbotv1.DeleteBindingRequest{Id: binding.GetId()}))
		require.NoError(t, err)
		deleted++
	}
	require.Equal(t, 1, deleted)
	t.Cleanup(func() {
		_, err := k.api.acc.CreateBinding(context.Background(), connect.NewRequest(&werbotv1.CreateBindingRequest{
			SubjectType: "user", SubjectId: k.alice, ResourceId: k.prod.String()}))
		require.NoError(t, err)
	})
	a.endWithin(t, asked, revoked)
	b.endWithin(t, asked, revoked)
	for way, l := range map[string]long{"the front": a, "werbot connect": b} {
		assert.Contains(t, l.exec.errOut.String(), "werbot: session closed: access revoked", way)
	}
	assert.NotZero(t, front.run(t, nil, "get", "pods").code, "the front")
	assert.NotZero(t, connected.run(t, nil, "get", "pods").code, "werbot connect")
}

// tokenRevoked: once the CLI session of werbot kube login is revoked, a new
// request with its token is refused within 30 s. A stream that runs goes on,
// as an SSH session after a logout, until such a request (docs/kubernetes.md).
func (k *kindStack) tokenRevoked(t *testing.T, bin kubectlBin) {
	whole := t // of the logins, which outlive the run that signed out
	for _, websocket := range []bool{true, false} {
		t.Run(protocols[websocket], func(t *testing.T) {
			defer func() { k.home, k.profile = k.cliLogin(whole, false) }() // for the next one
			kc := k.login(t, "prod")
			kc.kubectlBin, kc.websocket = bin, websocket
			all := k.long(t, kc)
			var cli uuid.UUID
			require.NoError(t, k.pool.QueryRow(context.Background(), `SELECT a.cli_session_id FROM session s JOIN app_session a ON a.id = s.app_session_id
				WHERE s.id = $1`, k.child(t, false).parent).Scan(&cli))
			asked := time.Now()
			_, err := werbotv1connect.NewCLISessionServiceClient(k.web, k.url).RevokeCLISession(context.Background(),
				connect.NewRequest(&werbotv1.RevokeCLISessionRequest{Id: cli.String()}))
			require.NoError(t, err)
			require.Eventually(t, func() bool { return kc.run(t, nil, "get", "pods").code != 0 },
				revoked+time.Second, time.Second, "a new request is refused")
			refused := time.Now()
			t.Logf("a new request is refused %s after the revoke", refused.Sub(asked).Round(time.Second))
			all.endWithin(t, refused, atOnce) // the refused request ends them
		})
	}
}

// connectDrops: what kubectl says of a command whose werbot connect lost its
// SSH connection. Over WebSocket it fails. Over SPDY kubectl takes a closed
// connection for the end of the command and reports success, also without a
// gateway between (seen against the API server of kind), so that is only logged.
func (k *kindStack) connectDrops(t *testing.T) {
	for _, bin := range []kubectlBin{k.kubectls[0], k.kubectls[len(k.kubectls)-1]} {
		for _, websocket := range []bool{true, false} {
			t.Run(bin.version+"/"+protocols[websocket], func(t *testing.T) {
				kc, cut := k.connect(t)
				kc.kubectlBin, kc.websocket = bin, websocket
				one := kc.start(t, "exec", "web", "--", "sh", "-c", "echo ready; sleep 300")
				one.says(t, "ready")
				cut()
				code := one.ends(t, time.Minute)
				t.Logf("kubectl %s over %s after the SSH connection dropped: exit code %d, stderr %q",
					bin.version, protocols[websocket], code, one.errOut.String())
				if websocket {
					assert.NotZero(t, code)
				}
			})
		}
	}
}
