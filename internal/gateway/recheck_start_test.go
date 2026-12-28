package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// endedBeside waits for the end of a session other than id and returns its id.
func (e *pipeEnv) endedBeside(t *testing.T, id uuid.UUID) (other uuid.UUID) {
	t.Helper()
	require.Eventually(t, func() bool {
		e.f.with(func(f *fakeControl) {
			for _, c := range f.ends {
				if c.id != id {
					other = c.id
				}
			}
		})
		return other != uuid.Nil
	}, 5*time.Second, 5*time.Millisecond)
	return other
}

// Access that ended while the server let the start wait (Ruling T8f-c): Open
// refuses every kind with ErrDenied before a module issues a credential on the
// target or a connector runs; the session ends access_revoked and frees its
// slot. The sweeper does not run here: the start asks for itself.
func TestOpenDecidesAgainAfterStart(t *testing.T) {
	withdrawn := map[string]func(t *testing.T, e *pipeEnv) *Policy{
		"no access": func(t *testing.T, e *pipeEnv) *Policy {
			return compileV(t, e.m, "v2", `forbid (principal, action, resource);`, res{"rfake", "fake", "fake"})
		},
		"locked resource": func(t *testing.T, e *pipeEnv) *Policy {
			return compileV(t, e.m, "v2", pipePolicies+`
@id("lock:l") forbid (principal, action, resource == Werbot::Resource::"rfake");`, res{"rfake", "fake", "fake"})
		},
		"resource gone": func(t *testing.T, e *pipeEnv) *Policy {
			return compileV(t, e.m, "v2", pipePolicies, res{"rblocker", "blocker", "blocker"})
		},
	}
	for name, policy := range withdrawn {
		for _, kind := range []Kind{KindExec, KindTerminal} {
			t.Run(name+"/"+string(kind), func(t *testing.T) {
				i := dynIssuer("dynamic_db_users", "fake")
				e := issuing(t, i)
				r := e.req("fake", kind)
				s, err := e.p.Open(t.Context(), r)
				require.NoError(t, err, "positive control: the access is there")
				e.p.abort(s)
				issued, _ := i.calls()
				require.Equal(t, 1, issued)

				e.f.onStart = func(context.Context) { e.f.setPolicy(policy(t, e)) }
				_, err = e.p.Open(t.Context(), r)
				require.ErrorIs(t, err, ErrDenied)
				issued, _ = i.calls()
				require.Equal(t, 1, issued, "nothing is issued on the target")
				id := e.endedBeside(t, s.ID)
				require.Equal(t, []string{"access_revoked"}, e.f.endsOf(id))
				require.Zero(t, e.p.active.used(), "the slot is free")
				// the spool names the session until the call that delivered its end has returned
				require.Eventually(t, func() bool { return !e.inHeartbeat(id) }, 5*time.Second, 5*time.Millisecond)
			})
		}
	}
}

// A stream is decided again with its target: a snapshot that takes the access
// refuses it before the gateway dials.
func TestOpenDecidesStreamAgainAfterStart(t *testing.T) {
	e := newPlainEnv(t)
	s, err := e.p.Open(t.Context(), e.target(KindStream, "pg:5432"))
	require.NoError(t, err, "positive control: the access is there")
	e.p.abort(s)
	e.f.onStart = func(context.Context) {
		e.f.setPolicy(e.plainSnapshot(t, `forbid (principal, action, resource);`, "v2", nil))
	}
	_, err = e.p.Open(t.Context(), e.target(KindStream, "pg:5432"))
	require.ErrorIs(t, err, ErrDenied)
	require.Zero(t, e.p.active.used())
}

// A newer snapshot that still allows the session lets it start, on the
// newer version.
func TestOpenKeepsAccessAfterStart(t *testing.T) {
	e := newPipeEnv(t, 10)
	e.f.onStart = func(context.Context) {
		e.f.setPolicy(compileV(t, e.m, "v2", pipePolicies, res{"rfake", "fake", "fake"}))
	}
	s := e.open(t, "fake", KindExec)
	require.Empty(t, e.p.active.toEvaluate("v2", false), "decided on the newer snapshot")
	c, _ := LookupConnector("fake")
	require.NoError(t, e.p.Run(t.Context(), s, c))
	require.Eventually(t, func() bool { return len(e.f.endsOf(s.ID)) == 1 }, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, []string{"closed"}, e.f.endsOf(s.ID))
}

// A long command that finds no place when it is decided again is refused as by a busy
// gateway: the session ends and frees its slot.
func TestOpenWithoutAPlaceAfterStart(t *testing.T) {
	e := newExecEnv(t)
	r := e.cmdReq("x", KindExec, "ls"+strings.Repeat(" /srv", 1000))
	takeTurns(t, sqlclass.NewQueue(1, 1))
	s, err := e.p.Open(t.Context(), r)
	require.NoError(t, err, "control")
	e.p.abort(s)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e.f.onStart = func(context.Context) {
		e.f.setPolicy(execPolicy(t, e.m, "v2", execTestPolicies))
		sqlclass.Turns = sqlclass.NewQueue(0, 1)
		time.AfterFunc(100*time.Millisecond, cancel)
	}
	_, err = e.p.Open(ctx, r)
	require.ErrorIs(t, err, ErrBusy)
	require.Equal(t, "Gateway is busy, try again later", openText(err, "x", KindExec, e.f.Policy()))
	id := e.endedBeside(t, s.ID)
	require.Equal(t, []string{"error"}, e.f.endsOf(id))
	require.Zero(t, e.p.active.used(), "the slot is free")
}

// While a session with a long command waits to be decided again, the rules change once more or
// an administrator or a held server ends it: that counts, and nothing is issued on the target.
func TestOpenDecidesOnTheRulesAfterTheWait(t *testing.T) {
	rules := func(text string) func(*testing.T, *pipeEnv) {
		return func(t *testing.T, e *pipeEnv) { e.f.setPolicy(execPolicy(t, e.m, "v3", text)) }
	}
	ends := func(cause error) func(*testing.T, *pipeEnv) {
		return func(_ *testing.T, e *pipeEnv) { e.p.active.TerminateAll(cause) }
	}
	for name, c := range map[string]struct {
		change func(*testing.T, *pipeEnv)
		reason string // of the end; "": it opens
	}{
		"allowed":    {rules(execTestPolicies), ""},
		"denied":     {rules(`forbid (principal, action, resource);`), "access_revoked"},
		"terminated": {ends(endCause("terminated")), "terminated"},
		"held":       {ends(ErrStaleHeld), "policy_stale"},
	} {
		t.Run(name, func(t *testing.T) {
			i := dynIssuer("dynamic_db_users", "execy")
			e := issuing(t, i)
			e.f.setPolicy(execPolicy(t, e.m, "v1", execTestPolicies))
			q := sqlclass.NewQueue(1, 1)
			takeTurns(t, q)
			e.f.onStart = func(ctx context.Context) {
				busy(ctx, q, func() { c.change(t, e) })
				e.f.setPolicy(execPolicy(t, e.m, "v2", execTestPolicies))
			}
			s, err := e.p.Open(t.Context(), e.cmdReq("x", KindExec, "ls"+strings.Repeat(" /srv", 1000)))
			issued, _ := i.calls()
			if c.reason == "" {
				require.NoError(t, err)
				require.Equal(t, 1, issued, "control")
				require.Empty(t, e.p.active.toEvaluate("v3", false), "decided on the last rules")
				e.p.abort(s)
				return
			}
			assert.Zero(t, issued)
			require.ErrorIs(t, err, ErrDenied)
			require.Equal(t, []string{c.reason}, e.f.endsOf(e.endedBeside(t, uuid.Nil)))
			require.Zero(t, e.p.active.used(), "the slot is free")
		})
	}
}
