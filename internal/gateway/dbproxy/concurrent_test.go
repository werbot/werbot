package dbproxy_test

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// parallel is how many requests of one session run at once.
const parallel = 64

// together runs fn(0) to fn(parallel-1) at once and waits for them.
func together(fn func(i int)) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range parallel {
		wg.Go(func() {
			<-start
			fn(i)
		})
	}
	close(start)
	wg.Wait()
}

// Requests of one session are checked in parallel: each one counts toward
// the query limit once, and a request that starts after a snapshot change is
// never decided by the old snapshot.
func TestGuardConcurrentCheck(t *testing.T) {
	t.Run("limit", func(t *testing.T) {
		const limit = 40
		e := newEnv(rules)
		e.limits = &gateway.AgentLimits{MaxQueries: limit}
		g := e.guard(t)
		var allowed, limited atomic.Int64
		together(func(i int) {
			switch v, _ := g.Check(t.Context(), dbproxy.Op{Kind: "request", Text: "GET /r/" + strconv.Itoa(i%8)}); {
			case v.Allow:
				allowed.Add(1)
			case v.Message == "query limit 40 reached":
				limited.Add(1)
			}
		})
		assert.EqualValues(t, limit, allowed.Load())
		assert.EqualValues(t, parallel-limit, limited.Load())
		assert.Empty(t, e.denials, "the limit is no denial of the policy")
	})
	t.Run("snapshot", func(t *testing.T) {
		e := newEnv(rules)
		g := e.guard(t)
		op := dbproxy.Op{Kind: "request", Text: "GET /"}
		require.True(t, check(t, g, op).Allow, "allowed and cached on the first snapshot")
		var changed atomic.Bool
		var stale atomic.Int64
		together(func(i int) {
			if i == parallel/2 {
				e.pdp.set(denyClasses("frozen", "", "read"))
				changed.Store(true)
			}
			after := changed.Load()
			if v, _ := g.Check(t.Context(), op); after && v.Allow {
				stale.Add(1)
			}
		})
		assert.Zero(t, stale.Load(), "no request of the new snapshot is decided by the old one")
		assert.Equal(t, "frozen", check(t, g, op).Message)
	})
}

// Every method that reads or changes the state of the session may run in
// parallel with the others (the race detector judges).
func TestGuardConcurrentMethods(t *testing.T) {
	e, g := writeEnv(t)
	together(func(i int) {
		name := "s" + strconv.Itoa(i%4)
		parse := dbproxy.Op{Kind: "parse", Text: "update t set a = $1", Statement: name, DB: "app"}
		v, _ := g.Check(t.Context(), parse)
		if len(v.Obligations) > 0 {
			_, _ = g.Approve(t.Context(), parse, v, noNotice)
		}
		_, _ = g.Check(t.Context(), dbproxy.Op{Kind: "execute", Text: parse.Text, Statement: name, DB: "app"})
		_, _ = g.Check(t.Context(), dbproxy.Op{Kind: "parse", Text: parse.Text, DB: "app"})
		g.Name("n" + name)
		g.Classify(parse.Text)
		g.Forget(name)
		for range 20 {
			if i%16 == 0 {
				e.pdp.set(denyClasses("ask ops", "approval", "write"))
			}
			g.Free()
		}
	})
	assert.NotEmpty(t, e.approved)
	assert.Equal(t, []string{"approval"}, check(t, g, query("update t set a = 1")).Obligations)
}

// A request that waits for its approval, asks for it or reports its denial
// does not stop the other requests of the session.
func TestGuardApproveDoesNotBlock(t *testing.T) {
	write := query("update t set a = 1")
	// other checks another request of g and fails when it does not end.
	other := func(t *testing.T, g *dbproxy.Guard) {
		done := make(chan bool, 1)
		go func() {
			v, _ := g.Check(t.Context(), query("select 1"))
			done <- v.Allow
		}()
		select {
		case ok := <-done:
			assert.True(t, ok)
		case <-time.After(5 * time.Second):
			t.Error("the other request is blocked")
		}
	}
	t.Run("wait", func(t *testing.T) {
		e, g := writeEnv(t)
		e.approve = func(ctx context.Context, in gateway.ApprovalInput, notify func(string, string, time.Duration) error) error {
			other(t, g)
			return approveWith(nil, time.Minute)(ctx, in, notify)
		}
		v, err := approve(t, g, write, func(string, string, time.Duration) error {
			other(t, g)
			return nil
		})
		require.NoError(t, err)
		assert.True(t, v.Allow)
	})
	t.Run("retry", func(t *testing.T) {
		_, a, g := retryEnv(t, "approved")
		a.before = func() { other(t, g) }
		assert.True(t, retry(t, g, write).Allow)
	})
	t.Run("denial", func(t *testing.T) {
		e := newEnv(rules)
		e.dialect.res[write.Text] = result(cWrite, nil, nil)
		e.pdp.rule = denyClasses("", "", "write")
		h, reported := e.hooks(), 0
		var g *dbproxy.Guard
		h.RecordDenial = func(gateway.ApprovalInput) {
			reported++
			other(t, g)
		}
		g = dbproxy.NewGuard(&gateway.Session{Recording: e.sink}, h, dbproxy.GuardConfig{Type: e.typ, Dialect: e.dialect})
		defer g.Close()
		assert.False(t, check(t, g, write).Allow)
		assert.Equal(t, 1, reported)
	})
}
