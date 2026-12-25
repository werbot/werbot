package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// asking opens "touch /srv/a", which needs an approval, in a child of kind and returns
// once its approvers are asked and its user is told; done gives the error of the open.
func (e *cageyEnv) asking(t *testing.T, ctx context.Context, kind Kind) (out *syncBuffer, done <-chan error) { //nolint:revive // t first, as in the other helpers
	t.Helper()
	out = &syncBuffer{}
	ch := make(chan error, 1)
	go func() {
		_, end, err := e.open(ctx, kind, "touch /srv/a", out)
		if err == nil {
			end(nil)
		}
		ch <- err
	}()
	require.Eventually(t, func() bool { return out.String() != "" && e.asked.waiting() == 1 }, 5*time.Second, time.Millisecond)
	assert.Equal(t, "Waiting for approval a1, timeout 5m\r\nhttps://werbot.test/requests/a1\r\n", out.String())
	assert.Empty(t, e.ctl.childStarts(), "nothing starts while it is waited for")
	return out, ch
}

func result(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the wait goes on")
		return nil
	}
}

// The user of a command that needs an approval reads that at once, with its link: on
// the error output, or on the output of a terminal. The approvers read the text of the
// connector, the rules and the record have the command.
func TestChildApproval(t *testing.T) {
	for _, kind := range []Kind{KindExec, KindTerminal} {
		t.Run(string(kind), func(t *testing.T) {
			e := newCageyEnv(t, cageyAsk)
			out, done := e.asking(t, t.Context(), kind)
			e.asked.decide("approved")
			require.NoError(t, result(t, done))
			assert.Contains(t, out.String(), "requests/a1\r\nApproved\r\n")
			ask := e.lastAsked(t)
			assert.Equal(t, "in a/b/c: touch /srv/a", ask.Command)
			assert.Equal(t, []string{"write"}, ask.Classes)
			starts := e.ctl.childStarts()
			require.Len(t, starts, 1)
			assert.Equal(t, "touch /srv/a", starts[0].command)
		})
	}
}

// Whatever ends the wait but an approval starts nothing, and so does an approval of a
// command that a newer rule refuses.
func TestChildApprovalStartsNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		during func(t *testing.T, e *cageyEnv, leave func())
		want   error
	}{
		"denied":            {func(_ *testing.T, e *cageyEnv, _ func()) { e.asked.decide("denied") }, ErrApprovalDenied},
		"expired":           {func(_ *testing.T, e *cageyEnv, _ func()) { e.asked.decide("expired") }, ErrApprovalTimeout},
		"the client left":   {func(_ *testing.T, _ *cageyEnv, leave func()) { leave() }, context.Canceled},
		"the parent ended":  {func(_ *testing.T, e *cageyEnv, _ func()) { e.p.active.Terminate(e.parent.ID, "terminated") }, endCause("terminated")},
		"access revoked":    {func(t *testing.T, e *cageyEnv, _ func()) { e.rule(t, "v2", `forbid (principal, action, resource);`) }, causeRevoked},
		"a new deny":        {newRule(cageyAsk + cageyNoWrite), ErrDenied},
		"a new deny of all": {newRule(cageyNoWrite), ErrDenied},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCageyEnv(t, cageyAsk)
			startSweeper(t, e.p)
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			_, done := e.asking(t, ctx, KindExec)
			tc.during(t, e, leave)
			require.ErrorIs(t, result(t, done), tc.want)
			assert.Empty(t, e.ctl.childStarts())
			assert.Zero(t, e.asked.waiting())
		})
	}
}

const cageyNoWrite = `@id("command:n")
forbid (principal, action in [Werbot::Action::"cagey.exec"], resource) when { context.classes.containsAny(["write"]) };` + "\n"

// newRule sets policies and then approves.
func newRule(policies string) func(*testing.T, *cageyEnv, func()) {
	return func(t *testing.T, e *cageyEnv, _ func()) {
		t.Helper()
		e.rule(t, "v2", policies)
		e.asked.decide("approved")
	}
}

// A terminal rule that came during the wait refuses the approved terminal.
func TestChildApprovalThenTerminalRule(t *testing.T) {
	e := newCageyEnv(t, cageyAsk)
	_, done := e.asking(t, t.Context(), KindTerminal)
	newRule(cageyAsk+cageyNoShell)(t, e, nil)
	require.ErrorIs(t, result(t, done), ErrShellDenied)
	assert.Empty(t, e.ctl.childStarts())
}

// A client without an error output is told nothing: its output is the command's.
func TestChildApprovalWithoutErrorOutput(t *testing.T) {
	e := newCageyEnv(t, cageyAsk)
	var out syncBuffer
	done := make(chan error, 1)
	go func() {
		_, _, end, err := e.parent.Child(t.Context(), ChildRequest{Kind: KindExec, Command: "touch /srv/a", Stdout: &out})
		if err == nil {
			end(nil)
		}
		done <- err
	}()
	require.Eventually(t, func() bool { return e.asked.waiting() == 1 }, 5*time.Second, time.Millisecond)
	e.asked.decide("approved")
	require.NoError(t, result(t, done))
	assert.Empty(t, out.String())
	assert.Equal(t, "touch /srv/a", e.lastAsked(t).Command, "the command without a text of the connector")
}
