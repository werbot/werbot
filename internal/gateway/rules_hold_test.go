package gateway

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
)

// newerPolicy stores the current Policy as a newer snapshot brings it.
func (e *pipeEnv) newerPolicy() {
	newer := *e.f.Policy()
	newer.version = "v2"
	e.f.setPolicy(&newer)
}

// TestOpenRefusedWhenModuleRulesChange: module rules that arrive while the
// server starts a session that asked its gates and filters before them refuse
// it as not ready. It ends "error" before anything is issued, its slot is free
// and the next one opens on the new rules. With the same rules it opens.
func TestOpenRefusedWhenModuleRulesChange(t *testing.T) {
	stream := func(e *pipeEnv) OpenRequest { return e.streamReq("fq") }
	exec := func(e *pipeEnv) OpenRequest { return e.cmdReq("x", KindExec, "ls") }
	for name, tc := range map[string]struct {
		agent bool
		req   func(e *pipeEnv) OpenRequest
		part  string // the module part of the snapshot
		newer bool   // the snapshot has another Policy, which allows the session too
	}{
		"terminal":                  {false, func(e *pipeEnv) OpenRequest { return e.req("x", KindTerminal) }, "mask", true},
		"command":                   {false, exec, "mask", true},
		"stream":                    {false, stream, "mask", true},
		"command of an agent":       {true, exec, "mask", true},
		"before its Policy is seen": {false, stream, "mask", false},
		"same rules":                {false, stream, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			e, apply, _ := rulesEnv(t, tc.agent)
			i := dynIssuer("dynamic_db_users", "execy", "filterq")
			e.p.cfg.Runtime.AddIssuer(i.issuer())
			apply("") // both digests are of a snapshot without rules
			e.f.onStart = func(context.Context) {
				apply(tc.part)
				if tc.newer {
					e.newerPolicy()
				}
			}
			s, err := e.p.Open(t.Context(), tc.req(e))
			if tc.part == "" {
				require.NoError(t, err)
				e.p.abort(s)
				return
			}
			require.ErrorIs(t, err, ErrNotReady)
			assert.Equal(t, "Gateway is not ready, try again later", openText(err, "x", tc.req(e).Kind, e.f.Policy()))
			assert.Contains(t, e.log.String(), "session: refused, the module rules changed while it opened")
			id := e.endedBeside(t, uuid.Nil)
			assert.Equal(t, []string{"error"}, e.f.endsOf(id))
			assert.Zero(t, e.p.active.used(), "the slot is free")
			assert.Empty(t, e.p.denials.take(), "no denial: the end of the session tells it")
			issued, _ := i.calls()
			assert.Zero(t, issued, "nothing is issued on the target")
			require.Eventually(t, func() bool { return !e.inHeartbeat(id) }, 5*time.Second, 5*time.Millisecond)

			s, err = e.p.Open(t.Context(), tc.req(e))
			require.NoError(t, err)
			assert.NotNil(t, s.filter, "the next one runs on the new rules")
			e.p.abort(s)
		})
	}
}

// TestHTTPOpenRefusedWhenModuleRulesChange: as above, for the session of a
// person on a web application.
func TestHTTPOpenRefusedWhenModuleRulesChange(t *testing.T) {
	env, apply, _ := rulesEnv(t, false)
	e := env.siteSessions()
	e.openHTTP(t, "app") // sets the app session; positive control
	e.f.onStart = func(context.Context) { apply("mask") }
	_, err := e.p.Open(t.Context(), e.req("app"))
	require.ErrorIs(t, err, ErrNotReady)
}

// TestChildRefusedWhenModuleRulesChange: as above, for a command in a session;
// the session of the command goes on with its rules.
func TestChildRefusedWhenModuleRulesChange(t *testing.T) {
	e := newChildEnv(t)
	e.p.cfg.Runtime = NewRuntime(e.reg, slog.New(slog.DiscardHandler))
	e.p.cfg.Runtime.OnSnapshot("pii", func(context.Context) error { return nil })
	_, _, end := e.child(t, &syncBuffer{})
	end(nil)
	e.f.onStart = func(context.Context) {
		snap := &gatewayv1.Snapshot{ModuleParts: map[string][]byte{"pii": []byte("mask")}}
		e.p.snapshotApplied(snap)
		e.p.modulesApplied(snap)
	}
	require.ErrorIs(t, e.refused(t, anExec), ErrNotReady)
	require.NoError(t, e.parentAlive())
	_, _, end = e.child(t, &syncBuffer{})
	end(nil)
}

// policyControl calls before, once, ahead of the next read of the Policy.
type policyControl struct {
	*fakeControl
	before func()
}

func (c *policyControl) Policy() *Policy {
	if f := c.before; f != nil {
		c.before = nil
		f()
	}
	return c.fakeControl.Policy()
}

// TestRulesAreReadAfterThePolicy: a snapshot that arrives when the started session
// is about to be decided again allows it, and its new module rules still refuse it.
func TestRulesAreReadAfterThePolicy(t *testing.T) {
	e, apply, _ := rulesEnv(t, false)
	ctl := &policyControl{fakeControl: e.f}
	e.p.ctl = ctl
	e.f.onStart = func(context.Context) {
		ctl.before = func() {
			apply("mask")
			e.newerPolicy()
		}
	}
	_, err := e.p.Open(t.Context(), e.streamReq("fq"))
	require.ErrorIs(t, err, ErrNotReady)
	require.Nil(t, ctl.before, "the snapshot arrived")
}

// readingEnv is rulesEnv for a module without a callback: its filter reads the
// part each time it is asked. apply applies a snapshot with that part.
func readingEnv(t *testing.T, agent bool) (e *pipeEnv, apply func(part string)) {
	t.Helper()
	e, _, _ = rulesEnv(t, agent)
	rt := NewRuntime(metrics.NewRegistry(), e.p.log)
	e.p.cfg.Runtime = rt
	spy := &filterSpy{}
	spy.set(func(context.Context) (sdk.SessionFilter, error) {
		if len(rt.SnapshotPart("pii")) == 0 {
			return nil, nil
		}
		return &tagFilter{tag: "x"}, nil
	})
	rt.AddOutputFilter(spy.filter())
	apply = func(part string) {
		snap := &gatewayv1.Snapshot{ModuleParts: map[string][]byte{"pii": []byte(part)}}
		e.p.snapshotApplied(snap)
		e.p.modulesApplied(snap)
	}
	apply("")
	return e, apply
}

// TestRulesReadWithoutCallback: rules that a filter reads by itself count too: new
// ones end the open stream of an agent and refuse a person whose session starts.
func TestRulesReadWithoutCallback(t *testing.T) {
	t.Run("stream of an agent", func(t *testing.T) {
		e, apply := readingEnv(t, true)
		s, client, done := e.runEnding(t)
		require.Equal(t, "a\n", lineTrip(t, client, "a\n"), "positive control: no rule, no filter")
		apply("mask")
		require.Equal(t, []string{"access_revoked"}, ended(t, e, s.ID, done))
	})
	t.Run("stream of an agent, issuer", func(t *testing.T) {
		e, _, _ := rulesEnv(t, true)
		rt := NewRuntime(metrics.NewRegistry(), e.p.log)
		e.p.cfg.Runtime = rt
		rt.AddIssuer(dynIssuer("dynamic_db_users", "filterq").issuer())
		e.p.snapshotApplied(&gatewayv1.Snapshot{})
		e.p.modulesApplied(&gatewayv1.Snapshot{})
		s, _, done := e.runEnding(t)
		e.p.snapshotApplied(&gatewayv1.Snapshot{ModuleParts: map[string][]byte{"dyncreds": []byte("role")}})
		require.Equal(t, []string{"access_revoked"}, ended(t, e, s.ID, done))
	})
	t.Run("person", func(t *testing.T) {
		e, apply := readingEnv(t, false)
		e.f.onStart = func(context.Context) { apply("mask") }
		_, err := e.p.Open(t.Context(), e.streamReq("fq"))
		require.ErrorIs(t, err, ErrNotReady)
		s, err := e.p.Open(t.Context(), e.streamReq("fq"))
		require.NoError(t, err)
		require.NotNil(t, s.filter, "the next one runs on the new rule")
		e.p.abort(s)
	})
}
