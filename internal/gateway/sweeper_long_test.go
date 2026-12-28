package gateway

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
)

// readsOnly lets u1 and u2 connect and run commands that only read.
const readsOnly = `
permit (principal, action == Werbot::Action::"execy.connect", resource);
@id("reads")
permit (principal, action == Werbot::Action::"execy.exec", resource) when { context.classes.contains("read") };`

// cat is a long command that reads, pipes one that takes much longer to check.
var cat, pipes = "cat" + strings.Repeat(" /srv/a", 1000), strings.Repeat(strings.Repeat("a|", 2000)+"a;", 4)

// longSessions runs a sweeper beside n sessions of u1 with command. clone adds one more.
func longSessions(t *testing.T, n int, command string) (e *pipeEnv, ids []uuid.UUID, clone func(func(*tracked)) uuid.UUID) {
	t.Helper()
	e = newExecEnv(t)
	e.m["u2"] = uuid.New()
	s := e.open(t, "x", KindExec)
	t.Cleanup(func() { e.p.abort(s) })
	typ, _ := connector.Lookup("execy")
	clone = func(change func(*tracked)) uuid.UUID {
		e.p.active.mu.Lock()
		defer e.p.active.mu.Unlock()
		c, id := *e.p.active.sessions[s.ID], uuid.New()
		c.c = newCounters(time.Now())
		c.req.Action, _ = typ.ExecAction()
		change(&c)
		e.p.active.sessions[id] = &c
		return id
	}
	for range n {
		ids = append(ids, clone(func(c *tracked) { c.req.Command = command }))
	}
	startSweeper(t, e.p)
	return e, ids, clone
}

// endsIn waits up to d for the end of id with cause.
func (e *pipeEnv) endsIn(t *testing.T, id uuid.UUID, d time.Duration, cause endCause) {
	t.Helper()
	require.Eventually(t, func() bool { return e.p.active.causeOf(id) != nil }, d, 5*time.Millisecond)
	require.Equal(t, error(cause), e.p.active.causeOf(id))
}

// A long command that only a rule for its class allows goes on over a new snapshot, and
// ends once the rule is gone, also when one more snapshot arrives meanwhile.
func TestSweepLongCommands(t *testing.T) {
	e, ids, _ := longSessions(t, 50, cat)
	e.f.setPolicy(execPolicy(t, e.m, "v2", readsOnly))
	for _, id := range ids {
		require.Eventually(t, func() bool { _, version := e.p.active.evaluationOf(id); return version == "v2" }, 30*time.Second, 5*time.Millisecond)
		require.NoError(t, e.p.active.causeOf(id))
	}
	writes := strings.ReplaceAll(readsOnly, `"read"`, `"write"`)
	e.f.setPolicy(execPolicy(t, e.m, "v3", writes))
	e.f.setPolicy(execPolicy(t, e.m, "v4", writes))
	for _, id := range ids {
		e.endsIn(t, id, 30*time.Second, causeRevoked)
	}
}

// While hundreds of long commands of one person wait for their check, the access of another
// person, its end by the clock and the limits of a session count as usual.
func TestSweepOthersDoNotWaitForLongCommands(t *testing.T) {
	e, _, clone := longSessions(t, 1000, pipes)
	other := func(change func(*tracked)) uuid.UUID {
		return clone(func(c *tracked) {
			c.req.User.ID, c.req.Command = e.m["u2"], "cat a"
			change(c)
		})
	}
	locked := other(func(*tracked) {})
	long := other(func(c *tracked) { c.req.Command = cat })
	opaque := strings.ReplaceAll(readsOnly, `contains("read")`, `containsAny(["read", "opaque"])`)
	e.f.setPolicy(execPolicy(t, e.m, "v2", opaque))
	time.Sleep(200 * time.Millisecond) // the sweeper is at the long ones
	shell := other(func(c *tracked) { c.kind, c.req.User.ID, c.req.Command = KindTerminal, e.m["u1"], cat })
	e.f.setPolicy(execPolicy(t, e.m, "v3", opaque+`forbid (principal == Werbot::User::"u2", action, resource);`))
	e.endsIn(t, locked, 2*time.Second, causeRevoked)
	e.endsIn(t, long, 2*time.Second, causeRevoked)
	e.endsIn(t, shell, 2*time.Second, causeRevoked)

	e.f.setPolicy(execPolicy(t, e.m, "v4", opaque))
	passed := other(func(*tracked) {})
	require.Eventually(t, func() bool { _, version := e.p.active.evaluationOf(passed); return version == "v4" }, 5*time.Second, 5*time.Millisecond)
	limited := other(func(c *tracked) { c.version, c.max = "v4", time.Second })
	idle := other(func(c *tracked) { c.version, c.idle = "v4", time.Second })
	e.endsIn(t, limited, 2*sweepEvery, causeMax)
	e.endsIn(t, idle, time.Second, causeIdle)
	require.NotEmpty(t, e.p.active.toEvaluate("v4", false), "control: long ones are left")
}

// The sessions that still wait keep their order before the others, as the new pass has
// them; one that is not in the new pass is dropped.
func TestSweepQueueKeepsItsOrder(t *testing.T) {
	a, b, c, d, gone := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	pass := func(host string, ids ...uuid.UUID) (out []evaluation) {
		for _, id := range ids {
			out = append(out, evaluation{id: id, host: host})
		}
		return out
	}
	require.Equal(t, pass("new", c, a, b, d), queued(pass("old", c, gone, a), pass("new", a, b, c, d)))
	require.Equal(t, pass("new", a, b), queued(nil, pass("new", a, b)))
	require.Empty(t, queued(pass("old", a), nil))
}
