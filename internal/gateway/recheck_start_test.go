package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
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
