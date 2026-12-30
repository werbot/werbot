package kubeproxy_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

// A rule on tar holds for every command of `kubectl cp`, the script of --retries too.
func TestCopyRunsTar(t *testing.T) {
	c, err := shellclass.New([]shellclass.Override{{Pattern: "tar", Classes: []shellclass.Class{shellclass.Secrets}}})
	require.NoError(t, err)
	deny := shellclass.CompilePaths([]shellclass.PathRule{{ID: "p", Globs: []string{"/var/**", "/tmp/**"}, Access: shellclass.AccessAny, Effect: shellclass.EffectDeny}})
	for _, args := range [][]string{copyOut, copyRetry, copyIn, {"tar", "--no-same-permissions", "--no-same-owner", "-xmf", "-", "-C", "/tmp"}} {
		a, hits, _ := c.AnalyzePlaceless(textOf(args...), deny)
		require.Contains(t, a.Classes, shellclass.Secrets, "%q", args)
		require.Equal(t, []string{"p"}, hits, "%q", args)
	}
	a, hits, _ := c.AnalyzePlaceless(textOf("cat", "/etc/hosts"), deny)
	require.NotContains(t, a.Classes, shellclass.Secrets, "positive control")
	require.Empty(t, hits)
}

// The client reads what refused its command in the words of the rule; of a copy the
// refusal speaks of copying.
func TestExecRefusedByRule(t *testing.T) {
	rule := func(cause error, message string) error {
		return &gateway.CommandDeniedError{Err: cause, Message: message, Reasons: []string{"command:7"}}
	}
	eachWay(t, shell, func(t *testing.T, e *execEnv, protocol string) {
		e.requireRuns(t, protocol)
		for _, c := range []struct {
			err  error
			text string
		}{
			{rule(gateway.ErrDenied, "ask the database team"), "ask the database team"},
			{rule(gateway.ErrDenied, ""), "access denied"},
			{rule(gateway.ErrApprovalDenied, ""), "approval denied"},
			{rule(gateway.ErrApprovalDenied, "ask ops"), "ask ops"},
			{gateway.ErrApprovalTimeout, "the approval timed out"},
			{gateway.ErrShellDenied, "an interactive shell is not allowed: a rule closes terminals on this cluster"},
		} {
			e.kids.err = c.err
			e.requireRefused(t, protocol, "werbot: exec denied: "+c.text, "echo", "hi")
			for _, args := range [][]string{copyOut, copyRetry, copyIn} {
				e.requireRefused(t, protocol, "werbot: copy denied: "+c.text, args...)
			}
		}
	})
}

// While a command waits for its approvers its client reads what the gateway tells it,
// on the error output or in the terminal, and the cluster gets nothing.
func TestExecWaitsForApproval(t *testing.T) {
	const notice = "Waiting for approval a1\r\n"
	eachWay(t, shell, func(t *testing.T, e *execEnv, protocol string) {
		var asked gateway.ChildRequest
		decided := make(chan struct{})
		e.kids.opening = func(_ context.Context, r gateway.ChildRequest) error {
			asked = r
			w := r.Stderr
			if r.Kind == gateway.KindTerminal {
				w = r.Stdout
			}
			if _, err := io.WriteString(w, notice); err != nil {
				return err
			}
			<-decided
			return nil
		}
		for i, tty := range []bool{false, true} {
			var out, errOut syncOutput
			told := &errOut
			o := remotecommand.StreamOptions{Stdout: &out, Stderr: &errOut, Tty: tty}
			if tty {
				told, o.Stderr = &out, nil
			}
			done := make(chan error, 1)
			go func() { done <- e.at.stream(t, protocol, execPath, command("echo", "hi"), o) }()
			require.Eventually(t, func() bool { return told.String() == notice }, 10*time.Second, time.Millisecond, "tty %v", tty)
			require.Len(t, e.api.Requests(), i, "the cluster got the exec before its approval")
			decided <- struct{}{}
			require.NoError(t, wait(t, done, 10*time.Second))
			require.Contains(t, out.String(), "hi\n")
			require.Equal(t, fmt.Sprintf(`exec in namespace "default", pod "web", container "app", %s a terminal, without input: echo hi`, map[bool]string{true: "with", false: "without"}[tty]), asked.Approval)
			require.Equal(t, "echo hi", asked.Command)
		}
	})
}

// A client that leaves ends the wait for the approvers of its command, which does not
// run then.
func TestExecWaitEndsWithClient(t *testing.T) {
	eachRaw(t, shell, func(t *testing.T, e *execEnv, connect func() *rawClient) {
		waits, left := make(chan struct{}), make(chan error, 1)
		e.kids.opening = func(ctx context.Context, _ gateway.ChildRequest) error {
			close(waits)
			<-ctx.Done()
			left <- context.Cause(ctx)
			return context.Cause(ctx)
		}
		c := connect()
		select {
		case <-waits:
		case <-time.After(10 * time.Second):
			t.Fatal("the command does not wait")
		}
		require.NoError(t, c.conn.Close())
		require.Error(t, wait(t, left, 10*time.Second))
		require.Empty(t, e.api.Requests())
		require.Equal(t, "deny", e.lines(t, 1)[0].Decision)
	})
}

// syncOutput is an output read while it is written.
type syncOutput struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *syncOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.Write(p)
}

func (o *syncOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}
