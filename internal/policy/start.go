package policy

import (
	"context"
	"net/netip"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// SessionStart is a session that a gateway asks the server to begin.
type SessionStart struct {
	UserID, ResourceID uuid.UUID
	Kind               connector.Kind
	IP                 netip.Addr
	Port               uint16 // target port of a stream or datagram; 0: terminal or exec
	Command            string // of an exec, or of a terminal that runs one
}

// AllowsStart decides in by the policy as the database has it now, with the steps of the
// gateway: connect, then the shell of a terminal, then the command. The gateway may hold an
// older policy. A step that only a second factor, an approval or the console would allow
// passes: the gateway has asked for them, and the server is not told how. A long command
// waits for its place first, so the policy is the one after the wait.
func (s *Service) AllowsStart(ctx context.Context, orgID uuid.UUID, in SessionStart) (ok bool, err error) {
	// no class rules counted (0): they are read after the wait, and few starts are decided at once
	if !sqlclass.CheckLong(ctx, in.UserID.String(), in.Command, 0, func() { ok, err = s.allowsStart(ctx, orgID, in) }) {
		return false, errNoTurn
	}
	return ok, err
}

func (s *Service) allowsStart(ctx context.Context, orgID uuid.UUID, in SessionStart) (bool, error) {
	c, err := s.prepare(ctx, orgID, subject{user: in.UserID}, in.ResourceID, in.IP, time.Time{})
	if err != nil {
		return false, err
	}
	steps, err := c.startSteps(in)
	if err != nil {
		return false, err
	}
	for _, r := range steps {
		if d := c.ps.Authorize(r); !d.Allow && len(d.Obligations) == 0 {
			return false, nil
		}
	}
	return true, nil
}

// startSteps are the requests that AllowsStart decides for in, in order.
func (c check) startSteps(in SessionStart) ([]Request, error) {
	connect := c.req
	connect.Kind, connect.Port = string(in.Kind), in.Port
	steps := []Request{connect}
	if shell, ok := c.typ.ShellAction(); ok && in.Kind == connector.KindTerminal {
		r := connect
		r.Action = shell
		steps = append(steps, r)
	}
	if in.Command == connector.SFTPCommand { // no shell command: each operation is decided on its own
		r := connect
		r.Action, _ = c.typ.SFTPAction()
		r.Command = in.Command
		return append(steps, r), nil
	}
	exec, ok := c.typ.ExecAction()
	if !ok || in.Command == "" && in.Kind != connector.KindExec {
		return steps, nil
	}
	a, err := analyze(c.snap, in.Command, c.res.Host, "")
	if err != nil {
		return nil, err
	}
	return append(steps, connect.withCommand(exec, in.Command, result(a, c.snap.PathEvalRules()))), nil
}
