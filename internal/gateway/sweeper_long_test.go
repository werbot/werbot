package gateway

import (
	"fmt"
	"slices"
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

// opaqueToo is readsOnly for commands of an unknown class as well.
var opaqueToo = strings.ReplaceAll(readsOnly, `contains("read")`, `containsAny(["read", "opaque"])`)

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

// passesOn waits up to d until id is allowed on version.
func (e *pipeEnv) passesOn(t *testing.T, id uuid.UUID, version string, d time.Duration) {
	t.Helper()
	require.Eventually(t, func() bool { _, v := e.p.active.evaluationOf(id); return v == version }, d, 5*time.Millisecond)
	require.NoError(t, e.p.active.causeOf(id))
}

// A long command that only a rule for its class allows goes on over a new snapshot, and
// ends once the rule is gone, also when one more snapshot arrives meanwhile.
func TestSweepLongCommands(t *testing.T) {
	e, ids, _ := longSessions(t, 50, cat)
	e.f.setPolicy(execPolicy(t, e.m, "v2", readsOnly))
	for _, id := range ids {
		e.passesOn(t, id, "v2", 30*time.Second)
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
	e, ids, clone := longSessions(t, 1000, pipes)
	other := func(change func(*tracked)) uuid.UUID {
		return clone(func(c *tracked) {
			c.req.User.ID, c.req.Command = e.m["u2"], "cat a"
			change(c)
		})
	}
	locked := other(func(*tracked) {})
	long := other(func(c *tracked) { c.req.Command = cat })
	e.f.setPolicy(execPolicy(t, e.m, "v2", opaqueToo))
	time.Sleep(200 * time.Millisecond) // the sweeper is at the long ones
	shell := other(func(c *tracked) { c.kind, c.req.User.ID, c.req.Command = KindTerminal, e.m["u1"], cat })
	e.f.setPolicy(execPolicy(t, e.m, "v3", opaqueToo+`forbid (principal == Werbot::User::"u2", action, resource);`))
	e.endsIn(t, locked, 2*time.Second, causeRevoked)
	e.endsIn(t, long, 2*time.Second, causeRevoked)
	e.endsIn(t, shell, 2*time.Second, causeRevoked)

	e.f.setPolicy(execPolicy(t, e.m, "v4", opaqueToo))
	passed := other(func(*tracked) {})
	e.passesOn(t, passed, "v4", 5*time.Second)
	limited := other(func(c *tracked) { c.version, c.max = "v4", time.Second })
	idle := other(func(c *tracked) { c.version, c.idle = "v4", time.Second })
	e.endsIn(t, limited, 2*sweepEvery, causeMax)
	e.endsIn(t, idle, time.Second, causeIdle)
	require.True(t, slices.ContainsFunc(ids, func(id uuid.UUID) bool {
		_, version := e.p.active.evaluationOf(id)
		return version != "v4"
	}), "long ones are left, and the first look confirmed none of them")
}

// A terminal with a long command that opened on an older snapshot is checked at the next
// tick. The first look asks for its shell, not for a command without a class.
func TestSweepLongCommandOfATerminal(t *testing.T) {
	e, ids, clone := longSessions(t, 1, cat)
	e.f.setPolicy(execPolicy(t, e.m, "v2", readsOnly+`permit (principal, action == Werbot::Action::"execy.shell", resource);`))
	e.passesOn(t, ids[0], "v2", 5*time.Second) // the pass of v2 is over
	// v2 refused the session late is a copy of: it has no command.
	late := clone(func(c *tracked) {
		c.cause, c.kind, c.version, c.req.Command = nil, KindTerminal, "older", cat
	})
	e.passesOn(t, late, "v2", 2*sweepEvery)
}

// With one new snapshot after the other every long command has its turn: none is checked a
// third time while another still waits for its first. A second time is possible: those
// checked before the first snapshot got here are behind the others in any order.
func TestSweepEveryLongCommandHasItsTurn(t *testing.T) {
	e, ids, _ := longSessions(t, 40, pipes)
	last, checks := map[uuid.UUID]string{}, map[uuid.UUID]int{}
	for _, id := range ids {
		_, last[id] = e.p.active.evaluationOf(id)
	}
	for n := 0; len(checks) < len(ids); n++ {
		require.Less(t, n, 1000, "%d of %d checked", len(checks), len(ids))
		e.f.setPolicy(execPolicy(t, e.m, fmt.Sprint("n", n), opaqueToo))
		for range 20 {
			time.Sleep(5 * time.Millisecond)
			most := 0
			e.p.active.mu.Lock() // all at one moment
			for _, id := range ids {
				if v := e.p.active.sessions[id].version; v != last[id] {
					last[id] = v
					checks[id]++
				}
				most = max(most, checks[id])
			}
			e.p.active.mu.Unlock()
			require.False(t, most > 2 && len(checks) < len(ids), "one was checked %d times, %d of %d never", most, len(ids)-len(checks), len(ids))
		}
	}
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
