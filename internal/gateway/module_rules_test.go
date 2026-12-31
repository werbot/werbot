package gateway

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// moduleRules is a filter env whose module "m" governs every session (a gate,
// and a filter with tag "x") while its part is not empty, as its callback
// read it. The callback waits for a value of run and returns it. apply stores
// a snapshot with the part "v2" and signals its Policy the way the tunnel does,
// on a goroutine as the callback waits; done tells that it returned.
type moduleRules struct {
	*pipeEnv
	t    *testing.T
	gate *testGate
	run  chan error
}

func newModuleRules(t *testing.T) *moduleRules {
	t.Helper()
	spy := &filterSpy{}
	r := &moduleRules{pipeEnv: newFilterEnv(t, spy), t: t, run: make(chan error), gate: &testGate{}}
	r.gate.admit = func(ctx context.Context, ctl sdkgw.GateControl) error { ctl.Start(); <-ctx.Done(); return nil }
	rt := r.p.cfg.Runtime
	rt.log = r.p.log
	var rule atomic.Value
	rule.Store("")
	rt.OnSnapshot("m", func(context.Context) error {
		if err := <-r.run; err != nil {
			return err
		}
		rule.Store(string(rt.SnapshotPart("m")))
		return nil
	})
	gate := r.gate.gate()
	gate.Applies = func(sdkgw.Session) bool { return rule.Load() != "" }
	rt.AddGate(gate)
	spy.set(func(context.Context) (sdk.SessionFilter, error) {
		if rule.Load() == "" {
			return nil, nil
		}
		return &tagFilter{tag: "x"}, nil
	})
	return r
}

func (r *moduleRules) apply(pol *Policy) (done <-chan struct{}) {
	c := &tunnelClient{log: r.p.log, changed: make(chan struct{}, 1), onSnapshot: r.p.snapshotApplied}
	c.onModules = func(s *gatewayv1.Snapshot) {
		assert.NotNil(r.t, r.p.cfg.Runtime.applying.Load(), "a session waits from before the Policy is stored")
		r.f.setPolicy(pol) // the stored Policy, which the fake control plane serves
		r.p.modulesApplied(s)
	}
	ch := make(chan struct{})
	go func() {
		defer close(ch)
		c.apply(&gatewayv1.Snapshot{Version: "v2", ModuleParts: map[string][]byte{"m": []byte("v2")}})
	}()
	synctest.Wait()
	return ch
}

// opened is the answer of an Open.
type opened struct {
	s   *Session
	err error
}

func (r *moduleRules) opening(ctx context.Context, req OpenRequest) <-chan opened {
	ch := make(chan opened, 1)
	go func() {
		s, err := r.p.Open(ctx, req)
		ch <- opened{s, err}
	}()
	synctest.Wait()
	return ch
}

// TestOpenUsesModuleRulesOfItsSnapshot: a session allowed by the Policy of a
// snapshot opens once the module callbacks of that snapshot have run, so the
// module's gate and filter govern it, a terminal as well as a stream.
func TestOpenUsesModuleRulesOfItsSnapshot(t *testing.T) {
	for name, req := range map[string]func(*pipeEnv) OpenRequest{
		"terminal": func(e *pipeEnv) OpenRequest { return e.req("fake", KindTerminal) },
		"stream":   func(e *pipeEnv) OpenRequest { return e.streamReq("fq") },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newModuleRules(t)
				applied := r.apply(r.f.policy)
				open := r.opening(t.Context(), req(r.pipeEnv))
				require.Empty(t, open, "the callback has not run yet")
				require.Zero(t, r.f.startCalls, "nothing started on the server")
				r.run <- nil
				<-applied
				o := <-open
				require.NoError(t, o.err)
				assert.NotNil(t, o.s.gate, "the gate governs it")
				assert.NotNil(t, o.s.filter, "the filter masks it")
				r.p.abort(o.s)
			})
		})
	}
}

// TestOpenWhileSnapshotsFollow: a second snapshot with the same rules right after
// the first does not hold a session that waited for the first; the next session
// waits for the second.
func TestOpenWhileSnapshotsFollow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newModuleRules(t)
		first := r.apply(r.f.policy)
		open := r.opening(t.Context(), r.streamReq("fq"))
		r.run <- nil
		<-first
		second := r.apply(r.f.policy)
		o := <-open
		require.NoError(t, o.err)
		assert.NotNil(t, o.s.gate)
		r.p.abort(o.s)

		open = r.opening(t.Context(), r.streamReq("fq"))
		require.Empty(t, open, "the second snapshot has callbacks of its own")
		r.run <- nil
		<-second
		o = <-open
		require.NoError(t, o.err)
		r.p.abort(o.s)
	})
}

// TestOpenRefusedWhenModuleRulesAreLate: a callback that takes longer than
// moduleSnapshotTimeout refuses the session as not ready, with a log line, and
// starts nothing on the server; a client that leaves ends its wait.
func TestOpenRefusedWhenModuleRulesAreLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newModuleRules(t)
		applied := r.apply(r.f.policy)
		ctx, leave := context.WithCancel(t.Context())
		left := r.opening(ctx, r.streamReq("fq"))
		leave()
		require.ErrorIs(t, (<-left).err, context.Canceled)

		start := time.Now()
		o := <-r.opening(t.Context(), r.streamReq("fq"))
		require.ErrorIs(t, o.err, ErrNotReady)
		assert.Equal(t, moduleSnapshotTimeout, time.Since(start))
		assert.Contains(t, r.log.String(), "session: refused, the modules have not applied the last snapshot")
		assert.ErrorContains(t, o.err, "the modules have not applied the last snapshot")
		assert.Zero(t, r.f.startCalls)
		assert.Zero(t, r.p.active.used(), "the slots are free")
		r.run <- nil
		<-applied
	})
}

// TestOpenRefusedWhenModuleFails: a module whose callback returned an error is
// unavailable to a session that waited for it and requires it.
func TestOpenRefusedWhenModuleFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newModuleRules(t)
		r.p.ctl, r.p.cfg.Modules = modulesControl{fakeControl: r.f, required: []string{"m"}}, []string{"m"}
		applied := r.apply(r.f.policy)
		open := r.opening(t.Context(), r.streamReq("fq"))
		require.Empty(t, open)
		r.run <- errors.New("bad part")
		<-applied
		require.ErrorIs(t, (<-open).err, ErrModuleUnavailable)
	})
}

// TestRevocationDoesNotWaitForModules: a snapshot that takes the access away
// ends the running session while the module callbacks of that snapshot still
// run, and refuses the next one at once.
func TestRevocationDoesNotWaitForModules(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newModuleRules(t)
		s, err := r.p.Open(t.Context(), r.req("fake", KindTerminal))
		require.NoError(t, err)
		ctx, stop := context.WithCancel(t.Context())
		swept := make(chan struct{})
		go func() { defer close(swept); r.p.sweep(ctx) }()
		synctest.Wait()

		start := time.Now()
		applied := r.apply(compileTest(t, r.m, "", nil, res{"rfake", "fake", "fake"}))
		require.ErrorIs(t, r.p.active.causeOf(s.ID), causeRevoked)
		require.ErrorIs(t, (<-r.opening(t.Context(), r.req("fake", KindTerminal))).err, ErrDenied)
		assert.Zero(t, time.Since(start), "nothing waited")
		select {
		case <-applied:
			t.Fatal("the callback still runs")
		default:
		}
		r.run <- nil
		<-applied
		stop()
		<-swept
		r.p.abort(s)
	})
}

// TestOpenWithoutModules: without a module callback a snapshot leaves nothing
// to wait for, and other parts refuse nobody.
func TestOpenWithoutModules(t *testing.T) {
	e := newPipeEnv(t, 10)
	e.p.cfg.Runtime = NewRuntime(e.reg, e.p.log)
	e.p.snapshotApplied(&gatewayv1.Snapshot{Version: "v2", ModuleParts: map[string][]byte{"m": []byte("v2")}})
	require.NoError(t, e.p.cfg.Runtime.awaitCallbacks(t.Context()))
	s := e.open(t, "fake", KindTerminal)
	require.NotEqual(t, uuid.Nil, s.ID)
	e.p.abort(s)
}

// TestOpenAfterApprovalUsesModuleRules: a command approved while a snapshot
// arrives is decided on that snapshot, so its session waits for the callbacks
// of that one.
func TestOpenAfterApprovalUsesModuleRules(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, a := newApprovalEnv(t, "")
		e.p.cfg.Runtime = NewRuntime(e.reg, e.p.log)
		run := make(chan struct{})
		e.p.cfg.Runtime.OnSnapshot("m", func(context.Context) error { <-run; return nil })
		open := (&moduleRules{pipeEnv: e}).opening(t.Context(), e.cmdReq("x", KindExec, "mkdir x"))
		snap := &gatewayv1.Snapshot{Version: "v2"}
		e.p.snapshotApplied(snap)
		e.f.setPolicy(execPolicy(t, e.m, "v2", approvalPolicies("")))
		go e.p.modulesApplied(snap)
		a.decide("approved")
		time.Sleep(time.Second)
		synctest.Wait()
		require.Empty(t, open, "the callback has not run yet")
		run <- struct{}{}
		o := <-open
		require.NoError(t, o.err)
		e.p.abort(o.s)
	})
}
