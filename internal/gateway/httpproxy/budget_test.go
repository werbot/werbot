package httpproxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// take asks l for n requests at now, which it must allow.
func take(t *testing.T, l *Limiter, n int, now time.Time) {
	t.Helper()
	for i := range n {
		ok, after := l.Allow(now)
		require.True(t, ok, "request %d of %d", i+1, n)
		require.Zero(t, after)
	}
}

// spent asks l for one request at now, which it must refuse for after.
func spent(t *testing.T, l *Limiter, now time.Time, after time.Duration) {
	t.Helper()
	ok, got := l.Allow(now)
	require.False(t, ok)
	require.Equal(t, after, got)
}

// One window: it starts full, gives one request back at its rate and never
// holds more than the whole budget.
func TestLimiterHetzner(t *testing.T) {
	l, now := SharedLimiter(uuid.New(), Budget{PerHour: 3600}), time.Now()
	take(t, l, 3600, now)
	spent(t, l, now, time.Second)
	spent(t, l, now.Add(999*time.Millisecond), time.Second)
	now = now.Add(time.Second)
	take(t, l, 1, now)
	spent(t, l, now, time.Second)
	now = now.Add(3 * time.Hour)
	take(t, l, 3600, now)
	spent(t, l, now, time.Second)
}

// Two windows: a request needs a share of both, and a refused one takes a
// share of neither.
func TestLimiterDigitalOcean(t *testing.T) {
	l, now := SharedLimiter(uuid.New(), Budget{PerHour: 5000, PerMinute: 250}), time.Now()
	take(t, l, 250, now)
	for range 1000 {
		spent(t, l, now, time.Second)
	}
	sent := 250
	for range 60 { // more than the hour gives: 5 000 and one back every 0.72 s
		now = now.Add(time.Minute)
		for ok := true; ok; {
			if ok, _ = l.Allow(now); ok {
				sent++
			}
		}
	}
	assert.Equal(t, 5000+5000, sent, "the refused requests took nothing from the hour")
	now = now.Add(10 * time.Second) // the minute has 41 again, the hour 13
	take(t, l, 13, now)
	spent(t, l, now, time.Second)
}

// The wait is that of the window that is empty for longest, in whole seconds,
// and it is enough.
func TestLimiterRetryAfter(t *testing.T) {
	now := time.Now()
	l := SharedLimiter(uuid.New(), Budget{PerMinute: 2})
	take(t, l, 2, now)
	spent(t, l, now, 30*time.Second)
	spent(t, l, now.Add(500*time.Millisecond), 30*time.Second)
	take(t, l, 1, now.Add(30*time.Second))

	l = SharedLimiter(uuid.New(), Budget{PerHour: 1, PerMinute: 1})
	take(t, l, 1, now)
	spent(t, l, now, time.Hour)
	spent(t, l, now.Add(time.Minute), 59*time.Minute)
	take(t, l, 1, now.Add(time.Hour))
}

// Callers that read the clock before they wait for the lock come out of order:
// an older time gives nothing back a second time.
func TestLimiterOlderTime(t *testing.T) {
	l, now := SharedLimiter(uuid.New(), Budget{PerMinute: 60}), time.Now()
	allowed := 0
	for range 100 {
		for _, at := range []time.Time{now.Add(10 * time.Second), now} {
			if ok, _ := l.Allow(at); ok {
				allowed++
			}
		}
	}
	assert.Equal(t, 60, allowed)
	take(t, l, 1, now.Add(11*time.Second))
}

// Everything that asks for a resource shares its budget; another resource, or
// the same one after its budget changed, has its own.
func TestSharedLimiterPerResource(t *testing.T) {
	id, b, now := uuid.New(), Budget{PerHour: 2}, time.Now()
	take(t, SharedLimiter(id, b), 1, now)
	take(t, SharedLimiter(id, b), 1, now)
	spent(t, SharedLimiter(id, b), now, 30*time.Minute)
	take(t, SharedLimiter(uuid.New(), b), 2, now)
	take(t, SharedLimiter(id, Budget{PerHour: 3}), 3, now)
	spent(t, SharedLimiter(id, b), now, 30*time.Minute)
	assert.Nil(t, SharedLimiter(id, Budget{}), "no window, no budget")
}

// What is kept for a resource goes once its budget is whole again, so deleted
// resources leave nothing; one that is not whole stays, whoever holds it.
func TestLimitersForgotten(t *testing.T) {
	budgets.mu.Lock()
	clear(budgets.windows) // of the other tests
	budgets.mu.Unlock()
	now := time.Now()
	b, busy := Budget{PerHour: 3600}, SharedLimiter(uuid.New(), Budget{PerHour: 2})
	for range 100 {
		take(t, SharedLimiter(uuid.New(), b), 1, now)
	}
	take(t, busy, 2, now)
	now = now.Add(time.Minute)
	take(t, SharedLimiter(uuid.New(), b), 1, now)
	budgets.mu.Lock()
	kept := len(budgets.windows)
	budgets.mu.Unlock()
	assert.Equal(t, 2, kept, "the busy one and the new one")
	spent(t, busy, now, 29*time.Minute)
}

// refill makes the budget of l whole.
func refill(l *Limiter) {
	budgets.mu.Lock()
	defer budgets.mu.Unlock()
	delete(budgets.windows, *l)
}

// overBudget checks that w is the refusal of a request past an hourly budget
// of one or two.
func overBudget(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	assert.Equal(t, ErrorBody{Error: "werbot: request budget exceeded"}, refusalOf(t, w, http.StatusTooManyRequests))
	after, err := strconv.Atoi(w.Header().Get("Retry-After"))
	require.NoError(t, err)
	assert.True(t, after > 1500 && after <= 3600, "Retry-After %d", after)
}

// A request past the budget is answered by the gateway, for a person and an
// agent, with and without rules. Its line says why; the policy did allow it, so
// it is no denial.
func TestBudget429(t *testing.T) {
	for name, h := range map[string]gateway.SessionHooks{"person": {}, "agent": {Limits: agent}} {
		for _, rule := range []rule{nil, allowAll} {
			t.Run(name+" rules "+strconv.FormatBool(rule != nil), func(t *testing.T) {
				u, denials := newUpstream(t, nil), 0
				h.RecordDenial = func(gateway.ApprovalInput) { denials++ }
				p, rec := l3Proxy(t, u, "digitalocean", &policy{rule: rule}, h, Config{Budget: SharedLimiter(uuid.New(), Budget{PerHour: 2})})
				for range 2 {
					w := do(p, get("/v2/droplets"))
					require.Equal(t, http.StatusOK, w.Code)
					assert.Empty(t, w.Header().Get("Retry-After"))
				}
				overBudget(t, do(p, get("/v2/droplets")))
				assert.Equal(t, 2, u.calls())
				assert.Zero(t, denials)
				line := lines(t, p, rec)[2]
				assert.Equal(t, http.StatusTooManyRequests, line.Status)
				assert.Equal(t, "werbot: request budget exceeded", line.Error)
				assert.Equal(t, "allow", line.Decision)
				assert.Equal(t, []string{"read"}, line.Classes)
			})
		}
	}
}

// Only a request that goes out is charged: one that is denied, refused, not
// approved or not ready leaves the budget as it was.
func TestBudgetNotSpentOnDeny(t *testing.T) {
	filter := func() *gateway.Filter { return gateway.NewFilter(&panFilter{}) }
	grpc := func() *http.Request { return post("/pkg.Service/Call", "application/grpc", "x") }
	remove := func() *http.Request { return request(http.MethodDelete, "/v2/droplets/1") }
	for _, c := range []struct {
		name   string
		rule   rule
		hooks  gateway.SessionHooks
		cfg    Config
		r      *http.Request
		status int
	}{
		{"denied by the policy", denyClass("destructive"), gateway.SessionHooks{}, Config{}, remove(), http.StatusForbidden},
		{"frames under the filter", allowAll, gateway.SessionHooks{Filter: filter()}, Config{}, grpc(), http.StatusForbidden},
		{"frames under the filter, no rule", nil, gateway.SessionHooks{Filter: filter()}, Config{}, grpc(), http.StatusForbidden},
		{"ambiguous path", allowAll, gateway.SessionHooks{}, Config{}, get("/a%2fb"), http.StatusBadRequest},
		{"approval denied", askFor("destructive"), gateway.SessionHooks{Approve: waits(func(context.Context, string) error {
			return gateway.ErrApprovalDenied
		})}, Config{}, remove(), http.StatusForbidden},
		{"approval pending", askFor("destructive"), gateway.SessionHooks{Limits: agent, Approver: &approver{}}, Config{}, remove(), http.StatusForbidden},
		{"no assertion", allowAll, gateway.SessionHooks{}, Config{JWT: true}, get("/x"), http.StatusServiceUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			u, ready := newUpstream(t, nil), false
			c.cfg.Budget = SharedLimiter(uuid.New(), Budget{PerHour: 1})
			c.cfg.Assertion = func() (string, error) {
				if !ready {
					return "", errors.New("not ready")
				}
				return "a.b.c", nil
			}
			p, _ := l3Proxy(t, u, "digitalocean", &policy{rule: c.rule}, c.hooks, c.cfg)
			require.Equal(t, c.status, do(p, c.r).Code)
			require.Zero(t, u.calls())
			ready = true
			require.Equal(t, http.StatusOK, do(p, get("/v2/droplets")).Code, "the budget is still there")
			overBudget(t, do(p, get("/v2/droplets")))
			assert.Equal(t, 1, u.calls())
		})
	}
}

// An approved request past the budget is not sent and keeps its approval: the
// same request passes on it once the budget has room.
func TestBudgetKeepsApproval(t *testing.T) {
	const command = "DELETE /v2/droplets/1"
	for _, agentSession := range []bool{false, true} {
		t.Run("agent "+strconv.FormatBool(agentSession), func(t *testing.T) {
			u, a := newUpstream(t, nil), &approver{granted: map[string]bool{command: true}}
			h := gateway.SessionHooks{Approver: a, Approve: waits(func(_ context.Context, c string) error {
				a.commands = append(a.commands, c)
				return nil
			})}
			if agentSession {
				h.Limits = agent
			}
			l := SharedLimiter(uuid.New(), Budget{PerHour: 1})
			p, rec := l3Proxy(t, u, "digitalocean", &policy{rule: askFor("destructive")}, h, Config{Budget: l})
			require.Equal(t, http.StatusOK, do(p, get("/v2/droplets")).Code)

			overBudget(t, do(p, request(http.MethodDelete, "/v2/droplets/1")))
			assert.Equal(t, 1, u.calls())
			refill(l)
			require.Equal(t, http.StatusOK, do(p, request(http.MethodDelete, "/v2/droplets/1")).Code)
			assert.Equal(t, http.MethodDelete, u.last(t).Method)
			assert.Equal(t, []string{command, command}, a.commands, "the same text finds the same approval")
			line := lines(t, p, rec)[1]
			assert.Equal(t, http.StatusTooManyRequests, line.Status)
			assert.Equal(t, "allow", line.Decision)
		})
	}
}

// Sessions of a person and of an agent that send at once never get more than
// the budget out.
func TestBudgetConcurrent(t *testing.T) {
	const budget, each = 20, 40
	u, id := newUpstream(t, nil), uuid.New()
	var refused atomic.Int64
	var wg sync.WaitGroup
	for _, h := range []gateway.SessionHooks{{}, {Limits: agent}} {
		p, _ := l3Proxy(t, u, "digitalocean", &policy{rule: allowAll}, h, Config{Budget: SharedLimiter(id, Budget{PerHour: budget})})
		for range each {
			wg.Go(func() {
				if do(p, get("/v2/droplets")).Code == http.StatusTooManyRequests {
					refused.Add(1)
				}
			})
		}
	}
	wg.Wait()
	assert.Equal(t, budget, u.calls())
	assert.EqualValues(t, 2*each-budget, refused.Load())
}

// A site without a budget waits for no lock and allocates nothing for it.
func TestNoBudgetCostsNothing(t *testing.T) {
	p, in, w := proxyTo(t, newUpstream(t, nil), Config{}), &inbound{}, httptest.NewRecorder()
	budgets.mu.Lock()
	defer budgets.mu.Unlock()
	assert.Zero(t, testing.AllocsPerRun(100, func() {
		if !p.charge(w, in) {
			t.Error("refused")
		}
	}))
	assert.Equal(t, http.StatusOK, do(p, get("/")).Code)
}
