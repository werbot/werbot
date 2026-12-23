package kubeproxy_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// An exec runs in a child session that has its command, its place and its output;
// the line of the parent has the full names, the identity and the masked command.
func TestExecRecorded(t *testing.T) {
	eachWay(t, shell, func(t *testing.T, e *execEnv, protocol string) {
		var out, errOut bytes.Buffer
		require.NoError(t, e.at.stream(t, protocol, execPath, command("echo", "hi", "a b"), remotecommand.StreamOptions{Stdout: &out, Stderr: &errOut}))
		require.Equal(t, "hi a b\n", out.String())
		require.Equal(t, "warning\n", errOut.String())

		k := e.kids.only(t)
		exit, err := k.end(t)
		require.NoError(t, err)
		require.Zero(t, exit)
		require.Equal(t, []any{gateway.KindExec, "default/web/app", "echo hi 'a b'"}, []any{k.req.Kind, k.req.Target, k.req.Command})
		require.ElementsMatch(t, []string{"o:hi a b\n", "o:warning\n"}, k.events)

		seen := e.only(t)
		require.Equal(t, []string{"werbot:alice", aliceID.String()}, []string{seen.User, seen.UID})
		require.Equal(t, []string{"devs", "ops"}, seen.Groups)
		require.Equal(t, map[string][]string{"werbot.io/session": {k.id.String()}}, seen.Extra, "the audit log of the cluster names the child")
		sent, err := url.ParseQuery(seen.Query)
		require.NoError(t, err)
		require.Equal(t, []string{"echo", "hi", "a b"}, sent["command"])

		l := e.lines(t, 1)[0]
		require.Equal(t, []string{"request", "allow", execPath, "command=***&command=***&command=***&container=app&stderr=***&stdout=***", "", ""},
			[]string{l.Kind, l.Decision, l.Path, l.Query, l.Error, l.SHA256})
		require.Equal(t, l.Method+" "+execPath, l.Command)
		require.Equal(t, http.StatusSwitchingProtocols, l.Status)
		require.Positive(t, l.DurationUS)
		require.Equal(t, "werbot:alice", l.Impersonated.User)
		require.Equal(t, []string{"devs", "ops"}, l.Impersonated.Groups)
	})
}

// A client that asks for one output gets a stream of that one, though a child
// session has both: the cluster refuses a stream it does not expect.
func TestExecOnlyStreamsAskedFor(t *testing.T) {
	eachWay(t, shell, func(t *testing.T, e *execEnv, protocol string) {
		var out bytes.Buffer
		require.NoError(t, e.at.stream(t, protocol, execPath, command("echo", "hi"), remotecommand.StreamOptions{Stdout: &out}))
		require.Equal(t, "hi\n", out.String())
	})
}

func TestExecTerminal(t *testing.T) {
	typed := func(ctx context.Context, c *kubetest.Command) error {
		if err := commands["size"](ctx, c); err != nil {
			return err
		}
		echo(c, 3)
		return nil
	}
	eachWay(t, typed, func(t *testing.T, e *execEnv, protocol string) {
		var out bytes.Buffer
		in, w := io.Pipe()
		defer w.Close()              //nolint:errcheck // the input stays open
		go io.WriteString(w, "ls\n") //nolint:errcheck // the output shows it
		require.NoError(t, e.at.stream(t, protocol, execPath, command("sh"),
			remotecommand.StreamOptions{Stdin: in, Stdout: &out, Tty: true, TerminalSizeQueue: &sizeQueue{{Width: 120, Height: 40}}}))
		require.Equal(t, "120x40\nls\n", out.String())
		k := e.kids.only(t)
		exit, _ := k.end(t)
		require.Zero(t, exit)
		require.Equal(t, gateway.KindTerminal, k.req.Kind)
		require.Equal(t, []string{"120x40", "ls\n", "120x40\nls\n"}, []string{k.of("r:"), k.of("i:"), k.of("o:")})
	})
}

func TestExecExitCode(t *testing.T) {
	eachWay(t, shell, func(t *testing.T, e *execEnv, protocol string) {
		for _, tty := range []bool{false, true} {
			err := e.at.stream(t, protocol, execPath, command("exit"), remotecommand.StreamOptions{Stdout: io.Discard, Tty: tty})
			var code utilexec.CodeExitError
			require.ErrorAs(t, err, &code)
			require.Equal(t, 3, code.ExitStatus())
		}
		for _, k := range e.kids.opened() {
			exit, err := k.end(t)
			require.NoError(t, err, "a command that failed is no session that failed")
			require.Equal(t, 3, exit)
		}
		require.Empty(t, e.lines(t, 2)[0].Error)
	})
}

func TestAttach(t *testing.T) {
	hello := func(_ context.Context, c *kubetest.Command) error {
		_, err := io.WriteString(c.Stdout, "hello")
		return err
	}
	eachWay(t, hello, func(t *testing.T, e *execEnv, protocol string) {
		var out bytes.Buffer
		attach := func() error {
			return e.at.stream(t, protocol, podsPath+"/web/attach", url.Values{"container": {"app"}}, remotecommand.StreamOptions{Stdout: &out, Tty: true})
		}
		require.NoError(t, attach())
		require.Equal(t, "hello", out.String())
		k := e.kids.only(t)
		require.Equal(t, []any{gateway.KindTerminal, "default/web/app", "attach"}, []any{k.req.Kind, k.req.Target, k.req.Command})
		require.Equal(t, "hello", k.of("o:"))
		require.Equal(t, podsPath+"/web/attach", e.lines(t, 1)[0].Path)
		e.kids.err = gateway.ErrDenied
		require.EqualError(t, attach(), "werbot: attach denied: access denied")
	})
}

// A path of an exec that is written in another way is an exec all the same; one
// that can be read in two ways is refused.
func TestEncodedExecPathRecorded(t *testing.T) {
	eachWay(t, shell, func(t *testing.T, e *execEnv, protocol string) {
		var out bytes.Buffer
		require.NoError(t, e.at.stream(t, protocol, podsPath+"/web/%65xec", command("echo", "hi"), remotecommand.StreamOptions{Stdout: &out}))
		require.Equal(t, "hi\n", e.kids.only(t).of("o:"))
		require.Equal(t, execPath, e.lines(t, 1)[0].Path, "the line has the path the cluster got")
		require.Equal(t, execPath, e.only(t).Path)

		require.ErrorContains(t, e.at.stream(t, protocol, podsPath+"/web%2Fexec", command("echo", "hi"), remotecommand.StreamOptions{Stdout: &out}), "werbot: ambiguous request path")
		require.Len(t, e.kids.opened(), 1)
		require.Len(t, e.api.Requests(), 1)
	})
}

// Nothing of the client reaches the cluster, and no request does, while the child
// session waits for its start.
func TestExecWaitsForChild(t *testing.T) {
	eachWay(t, shell, func(t *testing.T, e *execEnv, protocol string) {
		started, begin := make(chan struct{}), make(chan struct{})
		e.kids.opening = func(context.Context, gateway.ChildRequest) error { close(started); <-begin; return nil }
		in, w := io.Pipe()
		defer w.Close()              //nolint:errcheck // the input stays open
		go io.WriteString(w, "ls\n") //nolint:errcheck // the output shows it
		done := make(chan error, 1)
		var out bytes.Buffer
		go func() {
			done <- e.at.stream(t, protocol, execPath, command("line"), remotecommand.StreamOptions{Stdin: in, Stdout: &out})
		}()
		select {
		case <-started:
		case err := <-done:
			t.Fatal("the exec ended before its child opened: ", err)
		}
		time.Sleep(200 * time.Millisecond) // nothing to wait for but time
		require.Zero(t, e.api.Conns())
		close(begin)
		require.NoError(t, wait(t, done, 10*time.Second))
		require.Equal(t, "ls\n", out.String())
		require.Equal(t, "ls\n", e.kids.only(t).of("i:"))
	})
}

// An exec without a command, and one without the streams of a client, open nothing.
func TestExecRequestRefused(t *testing.T) {
	e := newExecEnv(t, (*execEnv).overHTTP, shell)
	require.NoError(t, e.at.stream(t, "SPDY", execPath, command("echo", "hi"), remotecommand.StreamOptions{Stdout: io.Discard}), "positive control")
	for _, q := range []string{"stdout=1", "stdout=1&command="} {
		requireStatus(t, e.do(t, http.MethodGet, execPath+"?"+q, "", wsHeaders...), http.StatusBadRequest, "BadRequest", "werbot: an exec needs a command")
	}
	for _, headers := range [][]string{{"Connection: Upgrade", "Upgrade: other"}, {"Connection: Upgrade", "Upgrade: websocket"}, {"Connection: Upgrade"}} {
		res := e.do(t, http.MethodGet, execPath+"?stdout=1&command=x", "", headers...)
		require.Equal(t, http.StatusBadRequest, res.StatusCode)
		require.Contains(t, res.Body, "v5.channel.k8s.io")
	}
	require.Len(t, e.kids.opened(), 1)
	require.Len(t, e.api.Requests(), 1)
	for _, l := range e.lines(t, 6)[1:] {
		require.Equal(t, []any{"deny", http.StatusBadRequest}, []any{l.Decision, l.Status})
		require.Nil(t, l.Impersonated)
	}
}

// A session without an identity upgrades nothing.
func TestExecNeedsIdentityOfSession(t *testing.T) {
	e := newShell(t)
	e.session.Child = (&children{}).open
	e.cfg.GroupMap[0].Groups = []string{"system:masters"}
	for _, verb := range []string{"exec", "portforward"} {
		res := e.do(t, http.MethodGet, podsPath+"/web/"+verb+"?command=x&stdout=1", "", wsHeaders...)
		require.Equal(t, http.StatusForbidden, res.StatusCode, verb)
	}
	require.Zero(t, e.api.Conns())
}

// A session has room for so many connections, those included whose client opened no
// stream yet and those whose client stays after the end of its command.
func TestExecStreamsBounded(t *testing.T) {
	begun := make(chan struct{}, kubeproxy.MaxStreams)
	e := newExecEnv(t, (*execEnv).overHTTP, func(ctx context.Context, c *kubetest.Command) error {
		echo(c, 5)
		begun <- struct{}{}
		if len(begun) > 1 { // the first ends
			<-ctx.Done()
		}
		return nil
	})
	h := e.half()
	stays := rawWebSocket(t, h)
	stays.requireEcho(t)
	exit, _ := e.kids.only(t).end(t)
	require.Zero(t, exit)
	waits := h.dial(t)
	upgradeSPDY(t, waits)
	for range kubeproxy.MaxStreams - 2 {
		rawWebSocket(t, h).requireEcho(t)
	}
	ask := func() int {
		res := e.open(t, http.MethodGet, execPath+"?stdout=1&command=x", "", wsHeaders...)
		_ = res.Body.Close()
		return res.StatusCode
	}
	require.Equal(t, http.StatusTooManyRequests, ask())
	requireStatus(t, e.do(t, http.MethodGet, execPath+"?stdout=1&command=x", "", wsHeaders...), http.StatusTooManyRequests, "TooManyRequests",
		"werbot: too many open exec, attach and port-forward streams in this session")
	require.Len(t, e.kids.opened(), kubeproxy.MaxStreams-1)
	for _, c := range []*gate{waits, stays.conn} {
		require.NoError(t, c.Close())
		require.Eventually(t, func() bool { return ask() == http.StatusSwitchingProtocols }, 5*time.Second, 10*time.Millisecond, "a client that left gives its place back")
	}
}
