package gateway

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// Errors of a command the approvers refused or did not decide in time.
var (
	ErrApprovalDenied  = errors.New("approval denied")
	ErrApprovalTimeout = errors.New("Approval timed out") //nolint:staticcheck // the user reads this text
	// ErrTooManyApprovals: past the limit of approval requests of the user nobody was asked.
	ErrTooManyApprovals = errors.New("too many approval requests, try again in a minute")
)

// CommandDeniedError is a refused command; Err is ErrDenied, ErrApprovalDenied or ErrTooManyApprovals,
// Message the @message of the deciding rule and Reasons the ids of the
// policies that decided it.
type CommandDeniedError struct {
	Err     error
	Message string
	Reasons []string
}

// Error is the text the user reads: "Command denied: <Message>"; without a
// message a refused approval reads "Command denied: approval denied" and a
// plain deny "Access denied", as a refused connection does. Past the limit of
// approval requests nobody denied it: "Command not run: <why>".
func (e *CommandDeniedError) Error() string {
	switch {
	case e.Message != "":
		return "Command denied: " + e.Message
	case errors.Is(e.Err, ErrApprovalDenied):
		return "Command denied: approval denied"
	case errors.Is(e.Err, ErrTooManyApprovals):
		return "Command not run: " + ErrTooManyApprovals.Error()
	}
	return "Access denied"
}

func (e *CommandDeniedError) Unwrap() error { return e.Err }

// withExecAction sets the action of r on req, which sftpCheck admitted, or
// else the exec action of typ when r runs a command: an exec, or a terminal
// with a command. A type without one runs no commands, and req stays a
// connect request.
func withExecAction(req AccessRequest, r OpenRequest, typ connector.Type) AccessRequest {
	switch {
	case r.Action != "":
		req.Action = r.Action
	case r.Kind == KindExec || (r.Kind == KindTerminal && r.Command != ""):
		req.Action, _ = typ.ExecAction()
	}
	return req
}

// commandInput is a command to check: Text runs in Cwd ("~" for an exec);
// Home, when set, resolves "~" in the paths and the path rules (a console line).
type commandInput struct {
	Text, Cwd, Home string
	Shown           string              // what the approvers read instead of Text, where it runs included; "": Text
	Redact          func(string) string // the text the approvers read without the session's credential; nil: none yet
}

// script is the text the approvers read: a console line with the cd to its cwd
// it runs after (ConsoleScript), an exec's command as it is, or Shown when set;
// through Redact when set.
func (in commandInput) script() string {
	text := cmp.Or(in.Shown, in.Text)
	if in.Home != "" {
		text = ConsoleScript(in.Cwd, in.Text)
	}
	if in.Redact != nil {
		text = in.Redact(text)
	}
	return text
}

// ConsoleScript is what the target runs for a console line: the line only in
// the checked cwd, or not at all.
func ConsoleScript(cwd, line string) string {
	return "cd -- " + ShellQuote(cwd) + " || exit 1\n" + line
}

// ShellQuote is s as one single-quoted shell word.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// withCommand returns req with the command of in analysed on p: its classes
// and paths, and the path rules they hit or leave. The command is classified
// with the snapshot class rules and the host of the resource. An sftp action
// only names its command: connector.SFTPCommand is no shell command, and each
// SFTP operation is decided on its own (Ruling G2). A command of a ChildExec
// type runs in a place of which neither the home nor the working folder is
// known (AnalyzePlaceless): Cwd and Home are not used.
func (p *Policy) withCommand(req AccessRequest, in commandInput) AccessRequest {
	req.Command = in.Text
	typ, _ := connector.Lookup(req.Resource.Type)
	if sftp, ok := typ.SFTPAction(); ok && req.Action == sftp {
		return req
	}
	if typ.ChildExec() {
		var a shellclass.Analysis
		a, req.PathHits, req.PathOutside = p.analyzePlaceless(in.Text)
		req.Classes, req.Paths = a.Strings()
		return req
	}
	ep, _, _ := req.Resource.Endpoint() // an invalid config leaves no host: every remote host is egress
	a := p.Analyze(in.Text, ep.Host, in.Cwd)
	if in.Home != "" {
		a = a.WithHome(in.Home)
	}
	req.Classes, req.Paths = a.Strings()
	req.PathHits, req.PathOutside = p.pathSet(in.Home).Eval(a.Paths, a.Unresolved)
	return req
}

// authorizeCommand decides the command of in on req.Action; a request without
// an action passes unchanged. A deny that only an approval lifts waits for the
// approvers, telling the user on notice, and is then decided again. It returns
// the decided request and the snapshot it was decided on: the session runs on
// that request's user and resource, and the sweeper re-decides it.
func (p *Pipeline) authorizeCommand(ctx context.Context, pol *Policy, req AccessRequest, in commandInput, notice io.Writer) (*Policy, AccessRequest, error) {
	if req.Action == "" {
		return pol, req, nil
	}
	var d Decision
	var err error
	if sqlclass.Long(in.Text, pol.patternBytes()) { // it waits for its place
		pol, req, d, err = p.decideAgain(ctx, req, in)
	} else {
		req = pol.withCommand(req, in)
		d = pol.Decide(req)
	}
	switch {
	case err != nil || d.Allow:
		return pol, req, err
	case !slices.Equal(d.Obligations, []string{ObligationApproval}):
		return pol, req, &CommandDeniedError{Err: ErrDenied, Message: d.Message, Reasons: d.Reasons}
	}
	if err := p.approve(ctx, req, d, in.script(), notice); err != nil {
		return pol, req, err
	}
	req.ApprovalGranted = true
	if pol, req, d, err = p.decideAgain(ctx, req, in); err == nil && !d.Allow {
		err = &CommandDeniedError{Err: ErrDenied, Message: d.Message, Reasons: d.Reasons}
	}
	return pol, req, err
}

// decideAgain analyses and decides the command of in on req.Action on the
// current snapshot at the current time, since a wait (for the approvers, or of a
// long command for its place) may have changed the resource, the membership,
// connect or the command and path rules. All of it is read once the command has
// its place; without one it is opaque and may touch any path, so the rules
// decide. A deny of connect refuses it, and so does a resource whose type or
// connector config (its endpoint included) changed: the approvers saw the old
// one.
func (p *Pipeline) decideAgain(ctx context.Context, req AccessRequest, in commandInput) (pol *Policy, cur AccessRequest, d Decision, err error) {
	decide := func(placed bool) {
		var ok bool
		pol = p.ctl.Policy()
		cur, ok = recheck(pol, evaluation{req: connectOf(req)}, p.now())
		if !ok || cur.Resource.Type != req.Resource.Type || !bytes.Equal(cur.Resource.Config, req.Resource.Config) {
			cur, err = req, &CommandDeniedError{Err: ErrDenied}
			return
		}
		cur.Action, cur.ApprovalGranted = req.Action, req.ApprovalGranted
		if placed {
			cur = pol.withCommand(cur, in)
		} else {
			cur.Command, cur.Classes = in.Text, []string{string(shellclass.Opaque)}
			cur.PathHits, cur.PathOutside = pol.PathEval(nil, in.Home, true)
		}
		d = pol.Decide(cur)
	}
	if !sqlclass.CheckLong(ctx, req.User.ID.String(), in.Text, p.ctl.Policy().patternBytes(), func() { decide(true) }) {
		decide(false)
	}
	return pol, cur, d, err
}

// connectOf is the connect request of a session's request.
func connectOf(req AccessRequest) AccessRequest {
	req.Action, req.Command, req.Classes, req.ApprovalGranted, req.Console = "", "", nil, false, false
	req.Paths, req.PathHits, req.PathOutside, req.SFTPOp = nil, nil, nil, ""
	return req
}

// commandAllowed re-decides the action of a session of kind. A shell passes
// only on a plain allow (a raw shell under a new console rule ends); so does
// the shell decision of a terminal with a command (Ruling O1). A command is
// analysed again from "~", for the current class and path rules, and decided
// with its approval; only a deny that no obligation lifts refuses it. A
// session without an action passes.
func commandAllowed(pol *Policy, req AccessRequest, kind Kind) bool {
	typ, _ := connector.Lookup(req.Resource.Type)
	shell, hasShell := typ.ShellAction()
	switch req.Action {
	case "":
		return true
	case shell:
		return pol.Decide(req).Allow
	}
	if kind == KindTerminal && hasShell && !shellAllowed(pol, req, shell) {
		return false
	}
	d := pol.Decide(pol.withCommand(req, commandInput{Text: req.Command, Cwd: "~"}))
	return d.Allow || len(d.Obligations) > 0
}

// shellAllowed is the plain allow of action shell for the user and resource of req.
func shellAllowed(pol *Policy, req AccessRequest, shell string) bool {
	s := connectOf(req)
	s.Action = shell
	return pol.Decide(s).Allow
}

// CommandErrorText is the text the user reads for a refused command or a
// failed check; anything else reads "Access denied".
func CommandErrorText(err error) string {
	switch {
	case errors.Is(err, ErrHeld):
		return HeldText
	case errors.Is(err, ErrNotReady):
		return "Gateway is not ready, try again later"
	case errors.Is(err, ErrApprovalTimeout):
		return ErrApprovalTimeout.Error()
	}
	if cd, ok := errors.AsType[*CommandDeniedError](err); ok {
		return cd.Error()
	}
	if pe, ok := errors.AsType[*ApprovalPendingError](err); ok {
		return pe.Error()
	}
	return "Access denied"
}

// controlErr maps a control plane error: an outage is ErrNotReady, anything else ErrDenied.
func controlErr(err error) error {
	if unreachable(err) {
		return fmt.Errorf("%w: %w", ErrNotReady, err)
	}
	return fmt.Errorf("%w: %w", ErrDenied, err)
}
