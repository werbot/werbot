package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// noShells refuses a terminal its shell.
const noShells = `@id("terminal:t") forbid (principal, action == Werbot::Action::"execy.shell", resource);`

// takeTurns gives long commands q for their places in the test.
func takeTurns(t *testing.T, q *sqlclass.Queue) {
	t.Helper()
	old := sqlclass.Turns
	sqlclass.Turns = q
	t.Cleanup(func() { sqlclass.Turns = old })
}

// busy lets another person have the only place of q for a moment, and calls change before it is
// free again.
func busy(ctx context.Context, q *sqlclass.Queue, change func()) {
	held := make(chan struct{})
	go q.RunAlone(ctx, "another person", func() {
		close(held)
		time.Sleep(200 * time.Millisecond) // the session waits meanwhile
		change()
	})
	<-held
}

// A long command that finds no place is opaque and may touch any path, so the rules decide;
// a short one passes. A running session is asked again without a place: it does not end
// because others are busy.
func TestLongCommandWithoutAPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := ids{}
		only, onlyText := pathRule(m, "p1", "only", "", "/srv/**")
		e := pathsPipeEnv(t, m, pathsPolicies+onlyText, only)
		base, long := e.consoleBase(t, "x"), "cat"+strings.Repeat(" /srv/a", 1000)
		check := func(ctx context.Context, command string) (AccessRequest, error) {
			_, req, err := e.p.authorizeCommand(ctx, e.p.ctl.Policy(), base, commandInput{Text: command, Cwd: "/srv", Home: "/home/u"}, nil)
			return req, err
		}
		_, err := check(t.Context(), long)
		require.NoError(t, err, "control")

		takeTurns(t, sqlclass.NewQueue(0, 1))
		_, err = check(t.Context(), "cat /srv/a")
		require.NoError(t, err, "a short command")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		req, err := check(ctx, long)
		require.EqualError(t, err, "Command denied: path outside allowed folders")
		require.Equal(t, []string{"opaque"}, req.Classes)
		require.Equal(t, long, req.Command, "the record keeps the command")
		require.Equal(t, time.Second, time.Since(start), "the wait ends with the request")

		require.True(t, commandAllowed(e.p.ctl.Policy(), req, KindExec), "a running session")
	})
}

// A shorter command that the class rules make dear waits like a long one, at its start and
// when the sweeper asks again.
func TestDearCommandWithoutAPlace(t *testing.T) {
	e := newExecEnv(t)
	dear := "ls" + strings.Repeat(" /srv", 800)
	takeTurns(t, sqlclass.NewQueue(0, 1))
	s, err := e.p.Open(t.Context(), e.cmdReq("x", KindExec, dear))
	require.NoError(t, err, "control: no class rules")
	defer e.p.abort(s)
	require.Empty(t, e.p.reevaluate(time.Now(), true), "control")

	pol := *e.p.ctl.Policy()
	pol.classifier, err = shellclass.New(slices.Repeat([]shellclass.Override{{Pattern: strings.Repeat("a", 250), Classes: []shellclass.Class{shellclass.Write}}}, 4))
	require.NoError(t, err)
	e.f.setPolicy(&pol)
	require.Len(t, e.p.reevaluate(time.Now(), true), 1, "the sweeper leaves it for its turn")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	running, _ := e.p.active.evaluationOf(s.ID)
	_, req, _ := e.p.authorizeCommand(ctx, &pol, running.req, commandInput{Text: dear, Cwd: "~"}, nil)
	require.Equal(t, []string{"opaque"}, req.Classes)
}

// What decides on a long command is read after the wait for its place: a rule that asks for an
// approval, the end of the access by the clock, before and after an approval, and the rule for
// the shell of a terminal. No session opens and nothing is issued on the target.
func TestLongCommandIsDecidedAfterTheWait(t *testing.T) {
	long, writes := "ls"+strings.Repeat(" /srv", 1000), "mkdir"+strings.Repeat(" x", 3000)
	const (
		permit = `permit (principal == Werbot::User::"u1", action, resource)`
		askAll = `@id("command:q") @obligation("approval") forbid (principal, action == Werbot::Action::"execy.exec", resource) unless { context.approval_granted };`
	)
	timed := strings.Replace(approvalPolicies(""), permit, fmt.Sprintf("%s when { context.now < %d }", permit, time.Now().Add(time.Minute).Unix()), 1)
	for name, c := range map[string]struct {
		rules, command string
		kind           Kind
		later          string // the rules after the wait; "": an hour is over
		want           error
		asked          int // for approvals
	}{
		"a rule that asks for an approval": {execTestPolicies, long, KindExec, execTestPolicies + askAll, ErrApprovalDenied, 1},
		"the end of the access":            {timed, long, KindExec, "", ErrDenied, 0},
		"the same after an approval":       {timed, writes, KindExec, "", ErrDenied, 1},
		"no shells any more":               {execTestPolicies, long, KindTerminal, execTestPolicies + noShells, ErrShellDenied, 0},
	} {
		t.Run(name, func(t *testing.T) {
			i := dynIssuer("dynamic_db_users", "execy")
			e := issuing(t, i)
			e.f.setPolicy(execPolicy(t, e.m, "v1", c.rules))
			var passed atomic.Int64
			e.p.now = func() time.Time { return time.Now().Add(time.Duration(passed.Load())) }
			q := sqlclass.NewQueue(1, 1)
			takeTurns(t, q)
			change := func() {
				if c.later == "" {
					passed.Store(int64(time.Hour))
				} else {
					e.f.setPolicy(execPolicy(t, e.m, "v2", c.later))
				}
			}
			a := &fakeApprovals{ttl: time.Minute, reqErr: errors.New("no")}
			if c.command == writes {
				a.status, a.reqErr, a.answered = "approved", nil, func() { busy(t.Context(), q, change) }
			} else {
				busy(t.Context(), q, change)
			}
			e.f.with(func(f *fakeControl) { f.approvals = a })

			_, err := e.p.Open(t.Context(), e.cmdReq("x", c.kind, c.command))
			require.ErrorIs(t, err, c.want)
			assert.Len(t, a.requests, c.asked)
			assert.Zero(t, e.startCalls(), "no session is recorded")
			issued, _ := i.calls()
			assert.Zero(t, issued)
			assert.Zero(t, e.p.active.used(), "the slot is free")
		})
	}
}

// holdPlace lets another person have the only place of q until free is called.
func holdPlace(q *sqlclass.Queue) (free func()) {
	held, done := make(chan struct{}), make(chan struct{})
	go q.RunAlone(context.Background(), "another person", func() { close(held); <-done })
	<-held
	return sync.OnceFunc(func() { close(done) })
}

// endedLong is a connection whose session with a long command ended by itself while its client
// holds the channel, without a call that waits.
func endedLong(t *testing.T) (*pipeEnv, *leftConn) {
	e := newExecEnv(t)
	s, err := e.p.Open(t.Context(), e.cmdReq("x", KindTerminal, "ls"+strings.Repeat(" /srv", 1000)))
	require.NoError(t, err)
	c := newLeftConn(0)
	cl, end := c.start()
	cl.granted = e.p.granted(s.ID)
	e.p.abort(s)
	c.idle.hold(cl)
	end(false, false)
	return e, c
}

// A connection asks for the long command of an ended session without a wait for a place: it
// stays while none is free, at most undecidedLimit. What does not depend on the command closes it
// at once.
func TestLongCommandOfAnEndedSession(t *testing.T) {
	forbid := `forbid (principal, action, resource);`
	noReads := execTestPolicies + `@id("command:r") forbid (principal, action == Werbot::Action::"execy.exec", resource) when { context.classes.contains("read") };`
	for name, f := range map[string]func(t *testing.T, e *pipeEnv, c *leftConn, q *sqlclass.Queue, free func()){
		"a place before the limit": func(t *testing.T, _ *pipeEnv, c *leftConn, q *sqlclass.Queue, free func()) {
			for range 3 { // the limit counts from the last answer
				time.Sleep(undecidedLimit - leftAccessCheck)
				free()
				time.Sleep(2 * leftAccessCheck)
				free = holdPlace(q)
			}
			free()
			c.requireStays(t)
		},
		"no place until the limit": func(t *testing.T, _ *pipeEnv, c *leftConn, _ *sqlclass.Queue, _ func()) {
			c.requireClosesIn(t, leftAccessCheck+undecidedLimit, lostReason)
		},
		"no place, the access is gone": func(t *testing.T, e *pipeEnv, c *leftConn, _ *sqlclass.Queue, _ func()) {
			e.f.setPolicy(execPolicy(t, e.m, "v2", forbid))
			c.requireClosesIn(t, leftAccessCheck, lostReason)
		},
		"no place, no shells any more": func(t *testing.T, e *pipeEnv, c *leftConn, _ *sqlclass.Queue, _ func()) {
			e.f.setPolicy(execPolicy(t, e.m, "v2", execTestPolicies+noShells))
			c.requireClosesIn(t, leftAccessCheck, lostReason)
		},
		"a place after a rule against the command": func(t *testing.T, e *pipeEnv, c *leftConn, _ *sqlclass.Queue, free func()) {
			e.f.setPolicy(execPolicy(t, e.m, "v2", noReads))
			time.Sleep(undecidedLimit/2 + time.Second)
			synctest.Wait()
			require.Zero(t, c.conn.Load(), "not decided")
			free()
			c.requireClosesIn(t, leftAccessCheck-time.Second, lostReason)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := sqlclass.NewQueue(1, 1)
				takeTurns(t, q)
				e, c := endedLong(t)
				free := holdPlace(q)
				defer free()
				f(t, e, c, q, free)
			})
		})
	}
}

// 64 connections of a person ask at the same moment for a long command that the rules
// refuse now: while one text of the person is checked, none of them parses its own.
func TestEndedSessionsAskOneAtATime(t *testing.T) {
	e := newExecEnv(t)
	s, err := e.p.Open(t.Context(), e.cmdReq("x", KindExec, "ls"+strings.Repeat(" /srv", 1000)))
	require.NoError(t, err)
	defer e.p.abort(s)
	e.f.setPolicy(execPolicy(t, e.m, "v2", strings.ReplaceAll(execTestPolicies, `"egress"`, `"read"`)))
	q := sqlclass.NewQueue(8, 8)
	takeTurns(t, q)
	var undecided atomic.Int64
	require.True(t, q.RunAlone(t.Context(), s.User.ID.String(), func() {
		var wg sync.WaitGroup
		for range maxLeftPerson {
			wg.Go(func() {
				if e.p.granted(s.ID)() {
					undecided.Add(1)
				}
			})
		}
		wg.Wait()
	}))
	require.Equal(t, int64(maxLeftPerson), undecided.Load())
	require.False(t, e.p.granted(s.ID)(), "with the place")
}
