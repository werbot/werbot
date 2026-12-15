package gateway

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestRefValueLeavesNoText: the value a session resolved from a store
// reference never leaves the gateway in text the user typed: the session
// result's command and paths, an operation's or a console line's approval,
// a refused console line with its paths and the querylog (through the
// Redact hook) carry [redacted] in its place, and the rest of the text
// stays.
func TestRefValueLeavesNoText(t *testing.T) {
	e, _, _ := newRefEnv(t)
	s := e.open(t, "fake", KindExec)
	defer e.p.abort(s)
	require.Equal(t, valueMarker, string(s.Secret.Value), "positive control: the session resolved the reference")
	typed, paths := "echo "+valueMarker, []string{"/home/u/" + valueMarker, "/etc/hosts"}
	redactedPaths := []string{"/home/u/[redacted]", "/etc/hosts"}
	check := func(name, got string) {
		t.Helper()
		require.Contains(t, got, "echo ", name+": the rest of the text stays")
		require.NotContains(t, got, valueMarker, name)
	}

	s.Console, s.Command, s.Paths = true, typed, paths
	r := s.result()
	check("session result", r.Command)
	require.Equal(t, redactedPaths, r.Paths, "session result paths")
	require.Equal(t, valueMarker, s.Paths[0][len("/home/u/"):], "the session keeps its own paths")
	check("operation approval", queryApproval(s, ApprovalInput{Command: typed}).Command)
	check("console approval", commandInput{Text: typed, Cwd: "/", Home: "/root", Redact: s.redactSent}.script())
	check("querylog hook", e.p.hooks(s).Redact(typed))
	e.p.denyCommand(&CommandDeniedError{Err: ErrDenied}, s, OpenRequest{}, AccessRequest{Command: typed, Paths: paths})
	denials := e.p.denials.take()
	require.Len(t, denials, 1)
	check("console denial", denials[0].GetTarget())
	require.Equal(t, redactedPaths, denials[0].GetPaths(), "console denial paths")
}

// TestShortValueStaysInSentText: text bound for the server (an approval, a
// query denial) keeps a credential value shorter than mask.MinSecretLen, as
// output masking does; a value of that length is redacted.
func TestShortValueStaysInSentText(t *testing.T) {
	s := &Session{Secret: Secret{Kind: "password", Value: []byte("abcd")}}
	in := ApprovalInput{Command: "cat abcd abc"}
	require.Equal(t, "cat [redacted] abc", queryApproval(s, in).Command, "positive control: approval")
	require.Equal(t, "cat [redacted] abc", queryDenialOf(s, in).GetTarget(), "positive control: query denial")
	s.Secret.Value = []byte("abc")
	require.Equal(t, "cat abcd abc", queryApproval(s, in).Command, "approval")
	require.Equal(t, "cat abcd abc", queryDenialOf(s, in).GetTarget(), "query denial")
}

// TestConsoleLineRedacted: a console line reaches the approvers without the
// session's credential value; the rest of the line stays.
func TestConsoleLineRedacted(t *testing.T) {
	e := pathsPipeEnv(t, ids{}, pathsPolicies+consoleOn("rc")+`
@id("command:w")
@obligation("approval")
forbid (principal, action == Werbot::Action::"consoley.exec", resource) when { context.classes.contains("write") }
unless { context.approval_granted };`)
	a := &fakeApprovals{ttl: time.Hour, status: "approved"}
	e.f.with(func(f *fakeControl) { f.approvals = a })
	s := e.open(t, "c", KindTerminal)
	defer e.p.abort(s)
	s.Secret = Secret{Kind: "password", Value: []byte(valueMarker)} // as resolved at login

	_, err := s.CheckCommand(t.Context(), "mkdir "+valueMarker, "/home/u", "/home/u", nil)
	require.NoError(t, err)
	require.Len(t, a.requests, 1)
	require.Equal(t, "cd -- '/home/u' || exit 1\nmkdir [redacted]", a.requests[0].Command)
}
