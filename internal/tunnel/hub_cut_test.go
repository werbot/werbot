package tunnel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// scrape is what /metrics answers from reg.
func scrape(reg *metrics.Registry) string {
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}

// wantCuts checks that n builds of org were cut: one line for each with the organization
// and the time, and their number in the metric.
func (r *buildRig) wantCuts(t *testing.T, org uuid.UUID, n int) {
	t.Helper()
	logs := string(r.logs.bytes())
	lines := 0
	for l := range strings.Lines(logs) {
		if strings.Contains(l, `level=ERROR msg="tunnel: build snapshot, cut at the time limit" org_id=`+org.String()) && strings.Contains(l, " ran=10s ") {
			lines++
		}
	}
	if all := strings.Count(logs, "level=ERROR"); lines != n || all != n {
		t.Errorf("%d lines about a cut build and %d errors in all, want %d:\n%s", lines, all, n, logs)
	}
	if got := metricValue(scrape(r.reg), "werbot_snapshot_builds_cut_total"); got != n {
		t.Errorf("the metric counts %d cut builds, want %d", got, n)
	}
}

// hungPools is a source of snapshots whose pool parts hang until their context ends.
type hungPools struct{ *buildRig }

func (hungPools) Pool(ctx context.Context, _ *gatewayv1.Snapshot, _, _ uuid.UUID) (*gatewayv1.Snapshot, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// The administrator sees each build that is cut, once, also when it was building for many pools.
func TestCutBuildIsReported(t *testing.T) {
	for name, c := range map[string]struct {
		plan  buildPlan
		pools bool // the pool parts hang
	}{
		"organization part": {plan: buildPlan{}},
		"pool parts":        {plan: buildPlan{takes: time.Second}, pools: true},
	} {
		t.Run(name, func(t *testing.T) {
			onBuildRig(t, func(t *testing.T, r *buildRig) {
				r.plan = func(uuid.UUID, int) buildPlan { return c.plan }
				if c.pools {
					r.hub.h.d.Snapshots = hungPools{r}
				}
				for range poolParallel + 2 {
					r.stream(t, r.a)
				}
				r.stream(t, r.b)
				r.change(r.a, "x") // built from 0.5 to 10.5, again from 11
				r.until(10400 * ms)
				r.wantCuts(t, r.a, 0)
				r.until(10600 * ms)
				r.wantCuts(t, r.a, 1)
				r.until(21100 * ms)
				r.wantCuts(t, r.a, 2)
			})
		})
	}
}

// The gateways that connect and wait for one build share its line.
func TestCutBuildOfConnectingGateways(t *testing.T) {
	onBuildRig(t, func(t *testing.T, r *buildRig) {
		r.plan = func(uuid.UUID, int) buildPlan { return buildPlan{} }
		pool, errs := uuid.New(), make(chan error, 3)
		ask := func() {
			_, _, err := r.hub.h.newSnapshot(t.Context(), r.a, pool)
			errs <- r.hub.h.fail(t.Context(), "build snapshot", err) // as Connect answers
		}
		go ask()
		synctest.Wait()
		go ask() // these two wait for the next build
		go ask()
		for range cap(errs) {
			if err := <-errs; connect.CodeOf(err) != connect.CodeUnavailable {
				t.Errorf("the gateway got %v, want unavailable", err)
			}
		}
		r.wantCuts(t, r.a, 2)
	})
}

// hungAuth are gateways whose authentication hangs until its context ends.
type hungAuth struct{ Gateways }

func (hungAuth) Authenticate(ctx context.Context, _, _ uuid.UUID, _ string) (Gateway, error) {
	<-ctx.Done()
	return Gateway{}, ctx.Err()
}

// The time limit can end a refresh before its build has begun.
func TestCutAuthenticationIsReported(t *testing.T) {
	onBuildRig(t, func(t *testing.T, r *buildRig) {
		r.hub.h.d.Gateways = hungAuth{}
		r.stream(t, r.a)
		r.change(r.a, "x")
		r.until(10600 * ms)
		r.wantCuts(t, r.a, 1)
	})
}

// A build of connecting gateways that fails by itself is logged for each of them.
func TestFailedBuildOfConnectingGateways(t *testing.T) {
	onBuildRig(t, func(t *testing.T, r *buildRig) {
		r.plan = func(uuid.UUID, int) buildPlan { return buildPlan{takes: time.Second, err: context.DeadlineExceeded} }
		pool := uuid.New()
		for range 3 {
			go func() {
				_, _, err := r.hub.h.newSnapshot(t.Context(), r.a, pool)
				_ = r.hub.h.fail(t.Context(), "build snapshot", err)
			}()
		}
		r.until(3 * time.Second)
		if logs := string(r.logs.bytes()); strings.Count(logs, `msg="tunnel: build snapshot" `) != 3 || strings.Contains(logs, "cut at the time limit") {
			t.Errorf("log:\n%s", logs)
		}
	})
}

// A build that fails by itself, also at a shorter limit of its own, and one that Shutdown ends are not cut.
func TestOtherEndsAreNotCut(t *testing.T) {
	for name, plan := range map[string]buildPlan{"failed": {takes: time.Second, err: context.DeadlineExceeded}, "shutdown": {}} {
		t.Run(name, func(t *testing.T) {
			onBuildRig(t, func(t *testing.T, r *buildRig) {
				r.plan = steps(plan)
				r.stream(t, r.a)
				r.change(r.a, "x")
				r.until(1600 * ms)
				r.hub.Shutdown()
				synctest.Wait()
				if logs := string(r.logs.bytes()); strings.Contains(logs, "cut at the time limit") || !strings.Contains(logs, "tunnel: build snapshot, retrying") {
					t.Errorf("log:\n%s", logs)
				}
				if got := metricValue(scrape(r.reg), "werbot_snapshot_builds_cut_total"); got != 0 {
					t.Errorf("the metric counts %d cut builds", got)
				}
			})
		})
	}
}

// A build that does not end at its limit has a line of its own 5 s later.
func TestBuildThatIgnoresItsLimitIsReported(t *testing.T) {
	onBuildRig(t, func(t *testing.T, r *buildRig) {
		r.plan = steps(buildPlan{takes: 20 * time.Second, deaf: true})
		r.stream(t, r.a)
		r.change(r.a, "x") // built from 0.5
		want := `"tunnel: a snapshot build goes on after its time limit, two of them stop the snapshots of the organization" org_id=` + r.a.String() + " ran=15s"
		r.until(15400 * ms)
		if logs := string(r.logs.bytes()); logs != "" {
			t.Fatalf("log before the 15 s:\n%s", logs)
		}
		r.until(30 * time.Second)
		if logs := string(r.logs.bytes()); strings.Count(logs, "level=ERROR") != 1 || !strings.Contains(logs, want) {
			t.Fatalf("log:\n%s\nwant one line with %s", logs, want)
		}
	})
}
