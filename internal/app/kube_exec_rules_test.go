package app

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// asked is an exec that waits for its approvers.
type asked struct {
	out, errOut syncBuffer
	done        chan error
	id          string // of the approval
}

// ask runs greet, whose rule needs an approval, in container of the pod web ("": none
// named) and returns once its user reads where it is approved. The cluster gets nothing.
func (k *execStack) ask(t *testing.T, cfg *rest.Config, protocol, container string, tty bool) *asked {
	t.Helper()
	q := url.Values{"command": {"greet"}, "stdout": {"true"}}
	a := &asked{done: make(chan error, 1)}
	o, told := remotecommand.StreamOptions{Stdout: &a.out, Tty: tty}, &a.out
	if tty {
		q.Set("tty", "true")
	} else {
		q.Set("stderr", "true")
		o.Stderr, told = &a.errOut, &a.errOut
	}
	if container != "" {
		q.Set("container", container)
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
	ran := len(k.execs())
	go func() { a.done <- x.StreamWithContext(context.Background(), o) }()
	a.id = k.pendingCommand(t)
	want := fmt.Sprintf("Waiting for approval %s, timeout 5m\r\n%s/activity/requests?id=%s\r\n", a.id, k.url, a.id)
	require.Eventually(t, func() bool { return told.String() == want }, settle, 10*time.Millisecond, "the user reads the link")
	require.Len(t, k.execs(), ran, "nothing goes to the cluster before the approval")
	return a
}

func (a *asked) end(t *testing.T) error {
	t.Helper()
	select {
	case err := <-a.done:
		return err
	case <-time.After(settle):
		t.Fatal("the command waits on")
		return nil
	}
}

// The rules of the server hold for a command in a pod, over both protocols: it waits
// for its approvers, who read where it runs, and each place asks for itself; a rule
// refuses a command, a copy or a terminal in words, and a new one ends what runs.
func TestKubeExecRules(t *testing.T) {
	k := startKubeExec(t)
	ctx := context.Background()
	cfg := k.front(t)
	carol := k.addAdmin(t, "carol")
	_, err := k.api.pol.CreateClassRule(ctx, connect.NewRequest(&werbotv1.CreateClassRuleRequest{Pattern: "greet", Classes: []string{"admin"}}))
	require.NoError(t, err)
	requestPolicy(t, signIn(t, k.url, "alice@example.com"), "pods", false, k.prod)
	k.commandRule(t, k.prod, "approval", "", "admin")
	k.commandRule(t, k.prod, "deny", "ask the storage team", "write") // tar
	for _, protocol := range []string{"WebSocket", "SPDY"} {
		require.Eventually(t, func() bool {
			err := kubectlExec(t, cfg, protocol, remotecommand.StreamOptions{Stdout: &syncBuffer{}}, "tar", "cf", "-", "/data")
			return err != nil && strings.Contains(err.Error(), "werbot: copy denied: ask the storage team")
		}, settle, 100*time.Millisecond, "the rules reach the gateway")
	}
	ran := len(k.execs())
	for _, protocol := range []string{"WebSocket", "SPDY"} {
		for _, place := range []struct {
			container, shown, terminal string
			approve                    bool
		}{
			{"app", `"app"`, "without", true},
			{"app", `"app"`, "with", false}, // approved a moment ago without a terminal
			{"side", `"side"`, "without", false},
			{"", "not named, the default one", "without", false},
			{"app", `"app"`, "without", true}, // a person asks each time
		} {
			a := k.ask(t, cfg, protocol, place.container, place.terminal == "with")
			var text string
			require.NoError(t, k.sys.QueryRow(ctx, "SELECT command FROM approval WHERE id = $1", a.id).Scan(&text))
			assert.Equal(t, fmt.Sprintf(`exec in namespace "default", pod "web", container %s, %s a terminal, without input: greet`, place.shown, place.terminal), text)
			if place.approve {
				_, err = carol.req.Approve(ctx, connect.NewRequest(&werbotv1.ApproveRequest{Id: a.id}))
				require.NoError(t, err)
				require.Equal(t, 3, execCode(a.end(t)))
				assert.Contains(t, a.out.String(), "hello from the pod")
				ran++
			} else {
				_, err = carol.req.Deny(ctx, connect.NewRequest(&werbotv1.DenyRequest{Id: a.id}))
				require.NoError(t, err)
				require.ErrorContains(t, a.end(t), "werbot: exec denied: approval denied")
			}
			require.Len(t, k.execs(), ran)
		}
	}

	_, err = k.api.pol.CreateTerminalRule(ctx, connect.NewRequest(&werbotv1.CreateTerminalRuleRequest{Name: "no-terminals", Mode: "console",
		Subjects: &werbotv1.Subjects{AllUsers: true}, ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{k.prod.String()}}}))
	require.NoError(t, err)
	for _, protocol := range []string{"WebSocket", "SPDY"} {
		require.Eventually(t, func() bool { // the rule on tar refuses it until this one is there, which is asked first
			err := kubectlExec(t, cfg, protocol, remotecommand.StreamOptions{Stdout: &syncBuffer{}, Tty: true}, "tar", "cf", "-", "/data")
			require.Error(t, err)
			return strings.Contains(err.Error(), "an interactive shell is not allowed: a rule closes terminals on this cluster")
		}, settle, 100*time.Millisecond)
	}
	running := waiting(t, cfg, "WebSocket")
	c := k.child(t, false)
	k.commandRule(t, k.prod, "deny", "", "opaque")
	requireEnds(t, running, "werbot: session closed: access revoked")
	k.requireEndedAs(t, c.id, "access_revoked")
}
