package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// TestModuleUpdatesStuck: once a module callback runs a second longer than its
// deadline, the gauge is 1 and /readyz, still 200, says so in a second line;
// only the log names the module. Both end with the callback.
func TestModuleUpdatesStuck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newModuleRules(t)
		h := newHTTPHandler(r.p, r.reg)
		requireState := func(gauge, body string) {
			t.Helper()
			require.Contains(t, r.metrics(t), "\nwerbot_gateway_module_updates_stuck "+gauge+"\n")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, body, rec.Body.String())
		}
		const named = `msg="gateway: module snapshot callback does not end, new sessions are refused" module=m`
		requireState("0", "ok")
		applied := r.apply(r.f.policy)
		time.Sleep(moduleStuckAfter - time.Millisecond)
		requireState("0", "ok")
		assert.NotContains(t, r.log.String(), named)

		time.Sleep(time.Millisecond)
		synctest.Wait()
		requireState("1", "ok\nmodule updates stuck, new sessions are refused\n")
		assert.Contains(t, r.log.String(), named)

		r.run <- nil
		<-applied
		requireState("0", "ok")
	})
}

// TestModuleUpdatesLate: a callback that ends at its deadline is not called stuck,
// and the line names the module that runs when the time of all is over.
func TestModuleUpdatesLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newPipeEnv(t, 1)
		rt := NewRuntime(e.reg, e.p.log)
		e.p.cfg.Runtime = rt
		rt.OnSnapshot("keeps", func(ctx context.Context) error { <-ctx.Done(); return nil })
		apply := func() {
			snap := &gatewayv1.Snapshot{}
			e.p.snapshotApplied(snap)
			e.p.modulesApplied(snap)
		}
		apply()
		time.Sleep(time.Minute)
		require.NotContains(t, e.log.String(), "does not end")

		rt.OnSnapshot("ignores", func(context.Context) error { time.Sleep(3 * time.Second); return nil })
		apply()
		require.Contains(t, e.log.String(), `new sessions are refused" module=ignores`)
		require.NotContains(t, e.log.String(), "module=keeps")
	})
}
