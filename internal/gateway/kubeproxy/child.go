package kubeproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/werbot/werbot/internal/gateway"
)

// childOutput is an output of a child session. Its error is told apart from one of
// the cluster: the child was cut or its client left.
type childOutput struct{ io.Writer }

type outputError struct{ error }

func (o childOutput) Write(p []byte) (int, error) {
	n, err := o.Writer.Write(p)
	if err != nil {
		err = outputError{err}
	}
	return n, err
}

// execOf is the command of child, whether it has a terminal or not. A terminal has one
// output.
func execOf(child *gateway.Session) *gateway.Exec {
	if t := child.Terminal; t != nil {
		return &gateway.Exec{Stdin: t, Stdout: t, SetExitStatus: t.SetExitStatus}
	}
	return child.Exec
}

// childStreams are those of the streams of child that o has, with the sizes of the
// client's terminal, which are recorded until stop returns.
func childStreams(child *gateway.Session, o StreamOptions, sizes <-chan TerminalSize) (_ Streams, stop func()) {
	x := execOf(child)
	var s Streams
	if o.Stdin {
		s.Stdin = x.Stdin
	}
	if o.Stdout {
		s.Stdout = childOutput{x.Stdout}
	}
	if o.Stderr {
		s.Stderr = childOutput{x.Stderr}
	}
	s.Resize, stop = recordSizes(sizes, child.Recording)
	return s, stop
}

// recordSizes passes the sizes of in on once rec has them; nil for a nil in.
func recordSizes(in <-chan TerminalSize, rec gateway.RecordingSink) (_ <-chan TerminalSize, stop func()) {
	if in == nil {
		return nil, func() {}
	}
	out, over, done := make(chan TerminalSize), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		defer close(out)
		for {
			select {
			case s, ok := <-in:
				if !ok {
					return
				}
				rec.Resize(int(s.Width), int(s.Height))
				select {
				case out <- s:
				case <-over:
					return
				}
			case <-over:
				return
			}
		}
	}()
	return out, func() { close(over); <-done }
}

// endOf is the end err of an exec or attach (verb) in the child of ctx: told to its
// client and kept in the journal and the log. When the child was cut, that is why it
// ended.
func (h *Handler) endOf(ctx context.Context, verb string, err error) (told, kept error) {
	_, exited := errors.AsType[*ExitError](err)
	out, refused := errors.AsType[outputError](err)
	switch {
	case err == nil || exited:
		return err, err
	case refused: // before the context of the caller ended too
		err = closed(out.error)
		return err, err
	case ctx.Err() != nil:
		err = closed(context.Cause(ctx))
		return err, err
	}
	return filterWords(h.filter, err), withoutWords(verb, err)
}

// cutAtEnd is why the child of ctx was cut although its command ended with err, a code of
// its own, nil when it was not: a part of the output that a filter held until the end was
// lost, or the session was ended in that moment. It is for after the end of the child.
func cutAtEnd(ctx context.Context, err error) *StatusError {
	_, exited := errors.AsType[*ExitError](err)
	cause := context.Cause(ctx)
	if err != nil && !exited || endText(cause) == "" {
		return nil
	}
	return closed(cause)
}

// filterWords is err of the cluster for the client of a session with the output filter f
// (nil: none), which its words pass as any other answer does. When f fails, nothing of
// them is left.
func filterWords(f *gateway.Filter, err error) error {
	s, ok := errors.AsType[*StatusError](err)
	if f == nil || !ok {
		return err
	}
	text, failure := f.Cell("", []byte(s.Message))
	if failure != nil {
		return filterFailed()
	}
	return &StatusError{Code: s.Code, Reason: statusReason.FindString(s.Reason), Message: string(text)}
}

// statusReason is the form of the reason of a Status of Kubernetes.
var statusReason = regexp.MustCompile(`^[A-Za-z]{1,64}$`)

// withoutWords is err of the cluster without what the cluster said, which may name the
// command and the addresses of its network: the code and the reason are left.
func withoutWords(verb string, err error) error {
	s, ok := errors.AsType[*StatusError](err)
	if !ok {
		return err
	}
	text := "the cluster refused the " + verb + ": " + strconv.Itoa(s.Code)
	return &StatusError{Code: s.Code, Reason: s.Reason, Message: strings.TrimSpace(text + " " + statusReason.FindString(s.Reason))}
}

// endReason is the form of an end reason of a session (gateway.ChildOpener); any
// other cause may name addresses.
var endReason = regexp.MustCompile(`^[a-z]+(_[a-z]+)*$`)

// endText is why cause ended a session, in words for its client, "" for any other cause.
func endText(cause error) string {
	switch {
	case errors.Is(cause, gateway.ErrStaleHeld):
		return gateway.HeldText
	case cause == nil || !endReason.MatchString(cause.Error()):
		return ""
	}
	return strings.ReplaceAll(cause.Error(), "_", " ")
}

// closed tells a client that its command was cut by the end of its session.
func closed(cause error) *StatusError {
	if errors.Is(cause, gateway.ErrFilterFailed) || cause != nil && cause.Error() == gateway.EndReasonFilterFailed {
		return filterFailed()
	}
	if why := endText(cause); why != "" {
		return forbidden("session closed: " + why)
	}
	return forbidden("the connection was closed") // the client left, or its request ended
}

func filterFailed() *StatusError { return forbidden("PII filter failed") }

func forbidden(text string) *StatusError {
	return &StatusError{Code: http.StatusForbidden, Reason: reasonForbidden, Message: "werbot: " + text}
}

// childRefusals are the reasons a child does not open that say more to a client
// than a denied access, in the words of the gateway. Those of agents are not among
// them: a cluster has none.
var childRefusals = []struct {
	err  error
	busy bool // not a refusal of this user
	text string
}{
	{gateway.ErrMFARequired, false, "a fresh second factor is required, run `werbot kube login` and try again"},
	{gateway.ErrParentEnded, false, "the session has ended, run the command again"},
	{gateway.ErrShellDenied, false, "an interactive shell is not allowed: a rule closes terminals on this cluster"},
	{gateway.ErrApprovalDenied, false, "approval denied"},
	{gateway.ErrApprovalTimeout, false, "the approval timed out"},
	{gateway.ErrTooManyApprovals, false, gateway.ErrTooManyApprovals.Error()},
	{gateway.ErrTooManySessions, false, gateway.ErrTooManySessions.Error()},
	{gateway.ErrRestricted, false, "file transfer is not allowed in this session"},
	{gateway.ErrFilterUnsupported, false, "PII masking is not supported for this command"},
	{gateway.ErrFilterFailed, false, "PII filter failed"},
	{gateway.ErrUnsupportedKind, false, "exec is not supported by this gateway"},
	{gateway.ErrUnsupportedType, false, "exec is not supported by this gateway"},
	{gateway.ErrChildUnsupported, true, "the server does not support exec yet, contact your administrator"},
	{gateway.ErrModuleUnavailable, true, "the gateway pool is missing a required module, contact your administrator"},
	{gateway.ErrBusy, true, "the gateway is busy, try again later"},
	{gateway.ErrSpoolMax, true, "the gateway is busy, try again later"},
	{gateway.ErrHeld, true, gateway.HeldText}, // before ErrNotReady, which it wraps
	{gateway.ErrNotReady, true, "the gateway is not ready, try again later"},
}

// childRefusal tells a client why the child for its exec, attach or copy (what) did not open.
// The text of err is not for it, it has what the server and the network said; the
// message of the rule that refused the command is.
func childRefusal(what string, err error) *StatusError {
	if gate, ok := errors.AsType[*gateway.GateError](err); ok {
		return forbidden(what + " denied: " + gate.Text)
	}
	if rule, ok := errors.AsType[*gateway.CommandDeniedError](err); ok && rule.Message != "" {
		return forbidden(what + " denied: " + rule.Message)
	}
	for _, r := range childRefusals {
		if !errors.Is(err, r.err) {
			continue
		}
		s := forbidden(what + " denied: " + r.text)
		if r.busy {
			s.Code, s.Reason = http.StatusServiceUnavailable, reasonUnavailable
		}
		return s
	}
	if endText(err) != "" { // cut before it opened
		return closed(err)
	}
	return forbidden(what + " denied: access denied")
}
