package kubeproxy_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// requireRefused runs an exec, which is refused with message; the cluster gets
// nothing, and the line says that it was refused.
func (e *execEnv) requireRefused(t *testing.T, protocol, message string, args ...string) {
	t.Helper()
	asked, had := len(e.api.Requests()), len(e.sink.kept())
	require.EqualError(t, e.at.stream(t, protocol, execPath, command(args...), remotecommand.StreamOptions{Stdout: io.Discard}), message)
	require.Len(t, e.api.Requests(), asked, "the cluster got the exec")
	l := e.lines(t, had+1)[had]
	require.Equal(t, []any{"deny", http.StatusForbidden, message}, []any{l.Decision, l.Status, l.Error})
	require.Nil(t, l.Impersonated)
}

// requireRuns is the positive control of a refusal.
func (e *execEnv) requireRuns(t *testing.T, protocol string) {
	t.Helper()
	had := len(e.sink.kept())
	require.NoError(t, e.at.stream(t, protocol, execPath, command("echo", "hi"), remotecommand.StreamOptions{Stdout: io.Discard}))
	e.lines(t, had+1)
}

func TestExecDeniedWithoutChild(t *testing.T) {
	eachWay(t, shell, func(t *testing.T, e *execEnv, protocol string) {
		e.requireRuns(t, protocol)
		e.mu.Lock()
		e.session.Child = nil
		e.mu.Unlock()
		e.requireRefused(t, protocol, "werbot: exec is not available", "echo", "hi")
	})
}

func TestExecDeniedByChildOpen(t *testing.T) {
	eachWay(t, shell, func(t *testing.T, e *execEnv, protocol string) {
		e.requireRuns(t, protocol)
		e.kids.err = fmt.Errorf("%w: internal: dial tcp 10.1.2.3:8443", gateway.ErrDenied)
		e.requireRefused(t, protocol, "werbot: exec denied: access denied", "echo", "hi")
		e.kids.err = &gateway.GateError{Text: "approval needed"}
		e.requireRefused(t, protocol, "werbot: exec denied: approval needed", "echo", "hi")
		require.Len(t, e.kids.opened(), 1)
	})
}

// Each reason a child does not open for has words of the gateway: what the server
// and the network said is for the log.
func TestChildRefusalTexts(t *testing.T) {
	const denied, busy = "werbot: exec denied: ", http.StatusServiceUnavailable
	for _, c := range []struct {
		err  error
		code int
		text string
	}{
		{gateway.ErrMFARequired, 403, denied + "a fresh second factor is required, run `werbot kube login` and try again"},
		{gateway.ErrParentEnded, 403, denied + "the session has ended, run the command again"},
		{gateway.ErrShellDenied, 403, denied + "an interactive shell is not allowed: a rule closes terminals on this cluster"},
		{gateway.ErrRestricted, 403, denied + "file transfer is not allowed in this session"},
		{gateway.ErrFilterUnsupported, 403, denied + "PII masking is not supported for this command"},
		{gateway.ErrFilterFailed, 403, denied + "PII filter failed"},
		{gateway.ErrUnsupportedKind, 403, denied + "exec is not supported by this gateway"},
		{gateway.ErrUnsupportedType, 403, denied + "exec is not supported by this gateway"},
		{gateway.ErrChildUnsupported, busy, denied + "the server does not support exec yet, contact your administrator"},
		{gateway.ErrModuleUnavailable, busy, denied + "the gateway pool is missing a required module, contact your administrator"},
		{gateway.ErrBusy, busy, denied + "the gateway is busy, try again later"},
		{gateway.ErrTooManySessions, 403, denied + "you have too many open sessions on this gateway, close some and try again"},
		{gateway.ErrSpoolMax, busy, denied + "the gateway is busy, try again later"},
		{gateway.ErrNotReady, busy, denied + "the gateway is not ready, try again later"},
		{gateway.ErrHeld, busy, denied + gateway.HeldText},
		{gateway.ErrStaleHeld, 403, "werbot: session closed: " + gateway.HeldText},
		{gateway.ErrDenied, 403, denied + "access denied"},
		{gateway.ErrApprovalDenied, 403, denied + "approval denied"},
		{gateway.ErrApprovalTimeout, 403, denied + "the approval timed out"},
		{&gateway.CommandDeniedError{Err: gateway.ErrTooManyApprovals}, 403, denied + "too many approval requests, try again in a minute"},
		{errors.New("something else"), 403, denied + "access denied"},
		{reason("terminated"), 403, "werbot: session closed: terminated"},
	} {
		err := c.err
		if _, cut := err.(reason); !cut { //nolint:errorlint // the value of the table
			err = fmt.Errorf("%w: dial tcp 10.1.2.3:8443: refused", c.err)
		}
		var got *kubeproxy.StatusError
		require.ErrorAs(t, kubeproxy.ChildRefusal(err), &got)
		require.Equal(t, []any{c.code, c.text}, []any{got.Code, got.Message}, c.err)
	}
}

// A child session names the whole command and where it runs, or there is none: the
// server would cut a longer text and drop bytes that are no text, without a word.
func TestExecUnrecordableRefused(t *testing.T) {
	e := newExecEnv(t, (*execEnv).overTLS, shell)
	long := func(n int) string { return strings.Repeat("a", n) }
	exec := func(container string, args ...string) string {
		return execPath + "?" + url.Values{"command": args, "container": {container}, "stdout": {"1"}}.Encode()
	}
	for _, longest := range []struct {
		path string
		q    url.Values
	}{{execPath, command("echo", long(64<<10-len("echo ")))},
		{podsPath + "/" + long(253) + "/exec", url.Values{"command": {"echo", "hi"}, "container": {long(300 - len("default//") - 253)}}}} {
		require.NoError(t, e.at.stream(t, "SPDY", longest.path, longest.q, remotecommand.StreamOptions{Stdout: io.Discard}), "positive control")
	}
	ran := e.kids.opened()
	require.Len(t, ran, 2)
	require.True(t, ran[0].req.Command == "echo "+long(64<<10-len("echo ")), "the longest command is whole")
	require.Len(t, ran[1].req.Target, 300)
	e.lines(t, len(ran)) // of the controls: written soon after their clients have the status

	const place, misnamed = "werbot: the name of the namespace, pod or container ", "werbot: the namespace, pod or container has a name kubernetes does not allow"
	for name, c := range map[string]struct{ target, message string }{
		"a long command":               {exec("app", "echo", long(64<<10-len("echo ")+1)), "werbot: the command is too long to be recorded"},
		"long once it is quoted":       {exec("app", "echo", strings.Repeat("'", 20000)), "werbot: the command is too long to be recorded"},
		"a command that is no text":    {exec("app", "echo", "a\xffb"), "werbot: the command is not valid UTF-8 text"},
		"a character in two arguments": {exec("app", "echo\xc3", "\xa9"), "werbot: the command is not valid UTF-8 text"},
		"a command with a NUL":         {exec("app", "echo", "a\x00b"), "werbot: the command is not valid UTF-8 text"},
		"a long container":             {exec(long(301-len("default/web/")), "echo"), place + "is too long to be recorded"},
		"a container that is no text":  {exec("a\xff", "echo"), place + "is not valid UTF-8 text"},
		"a container with a NUL":       {exec("a\x00", "echo"), place + "is not valid UTF-8 text"},
		"a long pod":                   {podsPath + "/" + long(300) + "/exec?command=echo&stdout=1", place + "is too long to be recorded"},
		"a container to attach to":     {podsPath + "/web/attach?stdout=1&container=a%FF", place + "is not valid UTF-8 text"},
		"a line in a container":        {exec("a\nb", "echo"), misnamed},
		"a character nobody sees":      {exec("a\u202eb", "echo"), misnamed},
		"a container in capitals":      {exec("App", "echo"), misnamed},
		"a dot in a container":         {exec("a.b", "echo"), misnamed},
		"a namespace that is none":     {"/api/v1/namespaces/a%20b/pods/web/exec?command=echo&stdout=1", misnamed},
		"a pod that is none":           {podsPath + "/Web/exec?command=echo&stdout=1", misnamed},
		"a container of 64 bytes":      {exec(long(64), "echo"), misnamed},
		"a pod of 254 bytes":           {podsPath + "/" + long(254) + "/exec?command=echo&stdout=1", misnamed},
		"a pod to attach to":           {podsPath + "/Web/attach?stdout=1", misnamed},
	} {
		had := len(e.sink.kept())
		res := e.open(t, http.MethodGet, c.target, "", wsHeaders...)
		if res.StatusCode == http.StatusSwitchingProtocols { // whose body would not end
			_ = res.Body.Close()
			t.Fatal("it ran: ", name)
		}
		requireStatus(t, read(t, res), http.StatusBadRequest, "BadRequest", c.message)
		l := e.lines(t, had+1)[had]
		require.Equal(t, []any{"deny", http.StatusBadRequest, c.message}, []any{l.Decision, l.Status, l.Error}, name)
	}
	require.Len(t, e.kids.opened(), len(ran))
	require.Len(t, e.api.Requests(), len(ran))
}

// The words of a cluster that refuses are for the client: they may name the command and
// the network of the cluster, so the journal and the log get the code and the reason. What
// the network said about one that cannot be reached is for neither.
func TestExecFailsAtCluster(t *testing.T) {
	failing := func(_ context.Context, c *kubetest.Command) error {
		switch c.Args[0] {
		case "echo":
			return nil
		case "odd":
			return &kubeproxy.StatusError{Code: 500, Reason: "dial tcp 10.1.2.3", Message: "odd"}
		}
		return &kubeproxy.StatusError{Code: 500, Reason: "InternalError", Message: `exec: "mysql -phunter2": not found`}
	}
	eachWay(t, failing, func(t *testing.T, e *execEnv, protocol string) {
		e.requireRuns(t, protocol)
		run := func(args ...string) error {
			had := len(e.sink.kept())
			err := e.at.stream(t, protocol, execPath, command(args...), remotecommand.StreamOptions{Stdout: io.Discard})
			e.lines(t, had+1) // soon after the client has the status; the next command would come between
			return err
		}
		require.EqualError(t, run("mysql -phunter2"), `exec: "mysql -phunter2": not found`)
		require.EqualError(t, run("odd"), "odd")
		e.up.fail(errors.New("dial tcp 10.1.2.3:6443: connect: connection refused"))
		require.EqualError(t, run("echo", "hi"), "werbot: kubernetes API unavailable")
		for i, message := range []string{"the cluster refused the exec: 500 InternalError", "the cluster refused the exec: 500", "werbot: kubernetes API unavailable"} {
			l := e.lines(t, 4)[i+1]
			require.Equal(t, []any{"allow", http.StatusSwitchingProtocols, message}, []any{l.Decision, l.Status, l.Error})
			exit, err := e.kids.opened()[i+1].end(t)
			require.Error(t, err)
			if i < 2 {
				require.EqualError(t, err, message, "the pipeline logs it")
			}
			require.Equal(t, -1, exit)
		}
	})
}

// Under an output filter the words of the cluster pass it, as those of any other answer
// do; of a filter that fails the client gets words of the gateway.
func TestExecFailureFiltered(t *testing.T) {
	const failed = "werbot: PII filter failed"
	refusing := func(context.Context, *kubetest.Command) error {
		return &kubeproxy.StatusError{Code: 500, Reason: "InternalError", Message: "no " + testPAN}
	}
	for name, c := range map[string]struct {
		fail bool // the filter, before the exec
		said string
	}{"masked": {false, "no [pan]"}, "failed": {true, failed}} {
		for in, enter := range execEntrances {
			t.Run(name+"/"+in, func(t *testing.T) {
				f := &panFilter{}
				e := newExecEnv(t, func(e *execEnv, t *testing.T, ctx context.Context) {
					e.hooks.Filter = gateway.NewFilter(f)
					enter(e, t, gateway.WithHooks(ctx, e.hooks))
				}, refusing)
				if c.fail {
					require.ErrorIs(t, e.hooks.Filter.Fail(), gateway.ErrFilterFailed)
				}
				require.EqualError(t, e.at.stream(t, "SPDY", execPath, command("x"), remotecommand.StreamOptions{Stdout: io.Discard}), c.said)
				if !c.fail { // a failed filter writes no line
					require.Equal(t, "the cluster refused the exec: 500 InternalError", e.lines(t, 1)[0].Error)
				}
			})
		}
	}
	err := kubeproxy.FilterWords(gateway.NewFilter(&panFilter{}), &kubeproxy.StatusError{Code: 500, Reason: testPAN, Message: "no " + testPAN})
	require.Equal(t, &kubeproxy.StatusError{Code: 500, Message: "no [pan]"}, err, "a reason that is no word is no reason")
}
