package policy

import (
	"cmp"
	"context"
	"fmt"
	"net/netip"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
	"github.com/werbot/werbot/internal/policy/dbq"
)

// CommandResult is the classes and paths of a command and the decision on it:
// the exec decision, or the connect decision when connect denies. Paths are
// the shellclass.PathRef texts in analysis order; PathHits and PathOutside
// the ids of the path rules of the whole organization it hits or leaves.
type CommandResult struct {
	Classes                      []string
	Paths, PathHits, PathOutside []string
	Decision
	// Transient marks a query the parser could not classify yet (warming
	// up, busy): its [opaque] and Decision say nothing about the text.
	Transient bool
}

// errNoTurn refuses a long command that found no place to be checked in.
var errNoTurn = fmt.Errorf("too many long commands are checked, try again later: %w", apperr.ErrUnavailable)

// maxCwdBytes bounds the cwd of TestCommand.
const maxCwdBytes = 1024

// TestCommand analyzes command from cwd ("" is "~") with the class rules of
// orgID and the host of the resource and decides it for userID from ip at the
// time at (zero: now): connect first, then the exec action of the resource
// type. A type with a query action and no exec action classifies command as
// SQL instead (testQuery); cwd is not used, nor for a ChildExec type.
func (s *Service) TestCommand(ctx context.Context, orgID, userID, resourceID uuid.UUID, command, cwd string, ip netip.Addr, at time.Time) (CommandResult, error) {
	if err := s.requireMember(ctx, orgID, userID); err != nil {
		return CommandResult{}, err
	}
	return s.testCommand(ctx, orgID, subject{user: userID}, resourceID, command, cwd, ip, at)
}

// TestCommandAgent is TestCommand for agentID of the snapshot of orgID (none:
// ErrNotFound), as its sponsor and itself, outside any run.
func (s *Service) TestCommandAgent(ctx context.Context, orgID, agentID, resourceID uuid.UUID, command, cwd string, ip netip.Addr, at time.Time) (CommandResult, error) {
	return s.testCommand(ctx, orgID, subject{agent: &agentID}, resourceID, command, cwd, ip, at)
}

func (s *Service) testCommand(ctx context.Context, orgID uuid.UUID, sub subject, resourceID uuid.UUID, command, cwd string, ip netip.Addr, at time.Time) (CommandResult, error) {
	c, err := s.prepare(ctx, orgID, sub, resourceID, ip, at)
	if err != nil {
		return CommandResult{}, err
	}
	return c.testCommand(ctx, command, cwd)
}

// testCommand decides command from cwd on the resource of c.
func (c check) testCommand(ctx context.Context, command, cwd string) (CommandResult, error) {
	exec, ok := c.typ.ExecAction()
	if !ok {
		if query, ok := c.typ.QueryAction(); ok {
			return c.testQuery(ctx, query, command)
		}
		return CommandResult{}, fmt.Errorf("resource type has no exec or query action: %w", apperr.ErrFailedPrecondition)
	}
	c.req.Kind = "exec"
	var (
		out CommandResult
		err error
	)
	if !sqlclass.CheckLong(ctx, actor(ctx).String(), command, c.snap.patternBytes(), func() { out, err = c.analyzed(command, cwd) }) {
		err = errNoTurn
	}
	if err != nil {
		return CommandResult{}, err
	}
	out.Decision, err = c.decide(ctx, c.req.withCommand(exec, command, out))
	return out, err
}

// decide decides connect and, when that allows, the operation, on a place (placed).
func (c check) decide(ctx context.Context, operation Request) (d Decision, err error) {
	err = placed(ctx, c.snap.OrgID, len(c.snap.CustomPolicies) > 0, func() error {
		if d = c.ps.Authorize(c.req); d.Allow {
			d = c.ps.Authorize(operation)
		}
		return nil
	})
	return d, err
}

// withCommand is r for command on action, with the classes and paths of a.
func (r Request) withCommand(action, command string, a CommandResult) Request {
	r.Action, r.Command, r.Classes = action, command, a.Classes
	r.Paths, r.PathHits, r.PathOutside = a.Paths, a.PathHits, a.PathOutside
	return r
}

// requireMember returns ErrNotFound unless userID is a member of orgID.
func (s *Service) requireMember(ctx context.Context, orgID, userID uuid.UUID) error {
	var member bool
	err := dbx.InOrg(ctx, s.deps.Pool, orgID, actor(ctx), func(tx pgx.Tx) (err error) {
		member, err = newStore(tx).IsMember(ctx, dbq.IsMemberParams{OrgID: orgID, UserID: userID})
		return err
	})
	if err == nil && !member {
		return fmt.Errorf("user not found: %w", apperr.ErrNotFound)
	}
	return err
}

// analyzed are the classes and paths of command on the resource of c and the path
// rules it hits or leaves, as the gateway finds them.
func (c check) analyzed(command, cwd string) (CommandResult, error) {
	rules := c.snap.PathEvalRules()
	if c.typ.ChildExec() {
		cl, err := classifier(c.snap)
		if err != nil {
			return CommandResult{}, err
		}
		a, hits, outside := cl.AnalyzePlaceless(command, shellclass.CompilePaths(rules))
		out := CommandResult{PathHits: hits, PathOutside: outside}
		out.Classes, out.Paths = a.Strings()
		return out, nil
	}
	a, err := analyze(c.snap, command, c.res.Host, cwd)
	if err != nil {
		return CommandResult{}, err
	}
	return result(a, rules), nil
}

// analyze analyzes command from cwd ("" is "~") as the gateway does with the
// class rules of snap; a cwd other than "~", "~/…" or a clean absolute path of
// at most maxCwdBytes without control characters is invalid.
func analyze(snap Snapshot, command, host, cwd string) (shellclass.Analysis, error) {
	cwd = cmp.Or(cwd, "~")
	if !validCwd(cwd) {
		return shellclass.Analysis{}, invalid("invalid cwd")
	}
	c, err := classifier(snap)
	if err != nil {
		return shellclass.Analysis{}, err
	}
	return c.Analyze(command, host, cwd), nil
}

// classifier classifies commands with the class rules of snap.
func classifier(snap Snapshot) (*shellclass.Classifier, error) {
	overrides := make([]shellclass.Override, len(snap.ClassRules))
	for i, r := range snap.ClassRules {
		overrides[i] = shellclass.Override{Pattern: r.Pattern, Classes: classesOf(r.Classes)}
	}
	c, err := shellclass.New(overrides)
	if err != nil {
		return nil, fmt.Errorf("policy: class rules: %w", err)
	}
	return c, nil
}

// patternBytes are the bytes of the class rule patterns of s (sqlclass.Long).
func (s Snapshot) patternBytes() (n int) {
	for _, r := range s.ClassRules {
		n += len(r.Pattern)
	}
	return n
}

func validCwd(cwd string) bool {
	return len(cwd) <= maxCwdBytes && utf8.ValidString(cwd) && path.Clean(cwd) == cwd &&
		(cwd == "~" || strings.HasPrefix(cwd, "~/") || strings.HasPrefix(cwd, "/")) &&
		strings.IndexFunc(cwd, unicode.IsControl) < 0
}

// result is the classes and paths of a and the path rules it hits or leaves.
func result(a shellclass.Analysis, rules []shellclass.PathRule) CommandResult {
	var out CommandResult
	out.Classes, out.Paths = a.Strings()
	out.PathHits, out.PathOutside = shellclass.EvalPaths(rules, a.Paths, a.Unresolved)
	return out
}

func classesOf(names []string) []shellclass.Class {
	out := make([]shellclass.Class, len(names))
	for i, n := range names {
		out[i] = shellclass.Class(n)
	}
	return out
}
