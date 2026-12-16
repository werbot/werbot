package gateway

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// runtimeRig is a pipeline of modules a and b with rt, and the tunnel client
// that applies its snapshots.
type runtimeRig struct {
	rt  *Runtime
	p   *Pipeline
	c   *tunnelClient
	reg *metrics.Registry
}

func newRuntimeRig(t *testing.T, logs *bytes.Buffer) runtimeRig {
	t.Helper()
	log, reg := slog.New(slog.NewTextHandler(logs, nil)), metrics.NewRegistry()
	rt := NewRuntime(reg, log)
	f := &fakeControl{connected: true}
	p := newPipeline(f, Config{Runtime: rt, Modules: []string{"a", "b"}, Metrics: reg}, log)
	p.spool = newTestSpool(t, f)
	t.Cleanup(p.stopNow)
	c := &tunnelClient{log: log, changed: make(chan struct{}, 1), onSnapshot: p.snapshotApplied, onModules: p.modulesApplied}
	return runtimeRig{rt: rt, p: p, c: c, reg: reg}
}

func TestRuntimeSnapshotParts(t *testing.T) {
	var logs bytes.Buffer
	r := newRuntimeRig(t, &logs)
	var calls []string
	var seen []byte
	panicNext := false
	r.rt.OnSnapshot("a", func(context.Context) error {
		calls = append(calls, "a")
		seen = r.rt.SnapshotPart("dyncreds")
		if panicNext {
			panic("callback bug")
		}
		return nil
	})
	r.rt.OnSnapshot("b", func(context.Context) error { calls = append(calls, "b"); return nil })

	part := []byte("dyncreds part")
	require.True(t, r.c.apply(&gatewayv1.Snapshot{Version: "v1", ModuleParts: map[string][]byte{"dyncreds": part}}))
	assert.Equal(t, part, r.rt.SnapshotPart("dyncreds"))
	assert.Equal(t, part, seen, "the parts are stored before the callbacks run")
	assert.Nil(t, r.rt.SnapshotPart("x"))
	assert.Equal(t, []string{"a", "b"}, calls, "once each, in the order added")

	require.True(t, r.c.apply(&gatewayv1.Snapshot{Version: "v1", ModuleParts: map[string][]byte{"dyncreds": part}}))
	assert.Equal(t, []string{"a", "b"}, calls, "the same version runs no callback")

	panicNext = true
	require.True(t, r.c.apply(&gatewayv1.Snapshot{Version: "v2"}))
	assert.Equal(t, []string{"a", "b", "a", "b"}, calls, "a callback that panics does not stop the next")
	assert.Nil(t, r.rt.SnapshotPart("dyncreds"), "the parts of the new snapshot")
	assert.True(t, r.rt.Unavailable("a"))
	assert.False(t, r.rt.Unavailable("b"))
	assert.Contains(t, logs.String(), `module=a`)

	var none *Runtime
	assert.Nil(t, none.SnapshotPart("dyncreds"), "a nil Runtime has no parts")
	assert.False(t, none.Unavailable("a"))
	assert.Equal(t, []string{"a", "b"}, none.Available([]string{"a", "b"}))
}

func TestRuntimeModuleUnavailable(t *testing.T) {
	var logs bytes.Buffer
	r := newRuntimeRig(t, &logs)
	var fail error
	r.rt.OnSnapshot("a", func(context.Context) error { return fail })
	r.rt.OnSnapshot("b", func(context.Context) error { return nil })

	require.True(t, r.c.apply(&gatewayv1.Snapshot{Version: "v1"}))
	assert.False(t, r.rt.Unavailable("a"), "positive control")
	assert.Equal(t, []string{"a", "b"}, r.p.heartbeat().GetModules())

	fail = errors.New("bad part")
	require.True(t, r.c.apply(&gatewayv1.Snapshot{Version: "v2"}))
	assert.True(t, r.rt.Unavailable("a"))
	assert.Equal(t, []string{"b"}, r.p.heartbeat().GetModules(), "the heartbeat leaves a out")
	assert.Contains(t, scrape(t, r.reg), `werbot_gateway_module_unavailable{module="a"} 1`)
	assert.Contains(t, logs.String(), "bad part")

	fail = nil
	require.True(t, r.c.apply(&gatewayv1.Snapshot{Version: "v3"}))
	assert.False(t, r.rt.Unavailable("a"), "available again after a callback that succeeds")
	assert.Equal(t, []string{"a", "b"}, r.p.heartbeat().GetModules())
	assert.Contains(t, scrape(t, r.reg), `werbot_gateway_module_unavailable{module="a"} 0`)
}

func TestRuntimeFailedPart(t *testing.T) {
	var logs bytes.Buffer
	r := newRuntimeRig(t, &logs)
	calls := 0
	r.rt.OnSnapshot("b", func(context.Context) error { calls++; return nil })

	require.True(t, r.c.apply(&gatewayv1.Snapshot{Version: "v1", ModuleParts: map[string][]byte{"b": []byte("b1")}}))
	assert.False(t, r.rt.Unavailable("b"), "positive control")

	assert.Equal(t, 1, calls, "positive control: b's callback runs")

	require.True(t, r.c.apply(&gatewayv1.Snapshot{Version: "v2", FailedParts: []string{"b"}}))
	assert.True(t, r.rt.Unavailable("b"), "a failed part makes its module unavailable")
	assert.Equal(t, 1, calls, "no callback for a module whose part failed")
	assert.Equal(t, []byte("b1"), r.rt.SnapshotPart("b"), "the previous part stays")
	assert.False(t, r.rt.Unavailable("a"))
	assert.Equal(t, []string{"a"}, r.p.heartbeat().GetModules())
	assert.Contains(t, scrape(t, r.reg), `werbot_gateway_module_unavailable{module="b"} 1`)

	require.True(t, r.c.apply(&gatewayv1.Snapshot{Version: "v3", ModuleParts: map[string][]byte{"b": []byte("b2")}}))
	assert.False(t, r.rt.Unavailable("b"), "a snapshot without it")
	assert.Equal(t, 2, calls)
	assert.Equal(t, []string{"a", "b"}, r.p.heartbeat().GetModules())
	assert.Equal(t, []byte("b2"), r.rt.SnapshotPart("b"))
}

// TestModuleCallbacksAfterPolicy: the module callbacks of a snapshot run
// after its Policy is stored, so they never delay a revocation, and under a
// deadline of moduleSnapshotTimeout: a callback that blocks until then fails
// its module.
func TestModuleCallbacksAfterPolicy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		r := newRuntimeRig(t, &logs)
		var seen string
		var waited time.Duration
		r.rt.OnSnapshot("a", func(ctx context.Context) error {
			if p := r.c.policy.Load(); p != nil {
				seen = p.Version()
			}
			start := time.Now()
			<-ctx.Done()
			waited = time.Since(start)
			return ctx.Err()
		})
		require.True(t, r.c.apply(&gatewayv1.Snapshot{Version: "v1"}))
		assert.Equal(t, "v1", seen, "the new Policy is stored before the callbacks run")
		assert.Equal(t, moduleSnapshotTimeout, waited)
		assert.True(t, r.rt.Unavailable("a"), "a callback past the deadline fails its module")
		assert.False(t, r.rt.Unavailable("b"))
	})
}

// TestModuleStateBeforeCallbacks: snapshotApplied, before the Policy, already
// gives the new parts and marks a module whose part failed unavailable; a
// module whose last callback failed stays unavailable until its callback
// succeeds (modulesApplied, after the Policy).
func TestModuleStateBeforeCallbacks(t *testing.T) {
	var logs bytes.Buffer
	r := newRuntimeRig(t, &logs)
	fail := errors.New("bad part")
	calls := 0
	r.rt.OnSnapshot("a", func(context.Context) error { calls++; return fail })
	require.True(t, r.c.apply(&gatewayv1.Snapshot{Version: "v1", ModuleParts: map[string][]byte{"b": []byte("b1")}}))
	require.True(t, r.rt.Unavailable("a"), "positive control: a's callback failed")

	fail = nil
	s := &gatewayv1.Snapshot{Version: "v2", ModuleParts: map[string][]byte{"b": []byte("b2")}, FailedParts: []string{"c"}}
	r.p.snapshotApplied(s)
	assert.Equal(t, []byte("b2"), r.rt.SnapshotPart("b"), "the new parts before the callbacks")
	assert.True(t, r.rt.Unavailable("c"), "a failed part before the callbacks")
	assert.True(t, r.rt.Unavailable("a"), "fail closed until a's callback succeeds")
	assert.Equal(t, 1, calls, "no callback yet")

	r.p.modulesApplied(s)
	assert.Equal(t, 2, calls)
	assert.False(t, r.rt.Unavailable("a"))
	assert.True(t, r.rt.Unavailable("c"))
}
