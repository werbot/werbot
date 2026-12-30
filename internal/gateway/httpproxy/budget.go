package httpproxy

import (
	"maps"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/time/rate"
)

const errBudget = "werbot: request budget exceeded"

// Budget is how many requests an application takes from the gateway; 0 is no
// limit of the window. Each window starts full and refills evenly.
type Budget struct{ PerHour, PerMinute int }

// Limiter charges the requests to one resource to its Budget, which every
// Limiter of the resource with the same Budget shares in this process.
type Limiter struct {
	resource uuid.UUID
	budget   Budget
}

// SharedLimiter is the Limiter of resource with budget b, nil for a b without
// a window.
func SharedLimiter(resource uuid.UUID, b Budget) *Limiter {
	if b.PerHour <= 0 && b.PerMinute <= 0 {
		return nil
	}
	return &Limiter{resource: resource, budget: b}
}

// windows are the token buckets of a Budget, one per limited window, and the
// latest time they were asked for.
type windows struct {
	last    time.Time
	buckets []*rate.Limiter
}

// budgets are the windows of each Limiter that are not full. A Limiter looks
// its own up for every request and full ones are dropped when another is
// added: a full window and a new one are the same, so neither a session nor
// the end of a resource has anything to release.
// ponytail: one lock for all resources and a sweep of them all per addition;
// shard it if budgets of thousands of requests a second come.
var budgets = struct {
	mu      sync.Mutex
	windows map[Limiter]*windows
}{windows: map[Limiter]*windows{}}

// Allow takes one request from every window at now, or none when one of them
// is empty: then retryAfter is the time until all have one, in whole seconds.
// Callers wait for the lock with the time they read before it: one older than
// the last is taken as the last, or what came back between them counts twice.
func (l *Limiter) Allow(now time.Time) (ok bool, retryAfter time.Duration) {
	budgets.mu.Lock()
	defer budgets.mu.Unlock()
	ws := budgets.windows[*l]
	if ws == nil {
		maps.DeleteFunc(budgets.windows, func(_ Limiter, ws *windows) bool { return ws.full(now) })
		ws = l.budget.windows()
		budgets.windows[*l] = ws
	}
	if now.Before(ws.last) {
		now = ws.last
	}
	ws.last = now
	for _, w := range ws.buckets {
		retryAfter = max(retryAfter, untilOne(w, now))
	}
	if retryAfter > 0 {
		return false, (retryAfter + time.Second - 1).Truncate(time.Second)
	}
	for _, w := range ws.buckets {
		w.AllowN(now, 1)
	}
	return true, 0
}

// windows are new, full windows of b.
func (b Budget) windows() *windows {
	ws := &windows{}
	if b.PerHour > 0 {
		ws.buckets = append(ws.buckets, rate.NewLimiter(rate.Limit(float64(b.PerHour)/time.Hour.Seconds()), b.PerHour))
	}
	if b.PerMinute > 0 {
		ws.buckets = append(ws.buckets, rate.NewLimiter(rate.Limit(float64(b.PerMinute)/time.Minute.Seconds()), b.PerMinute))
	}
	return ws
}

// untilOne is the time from now until w has a request to give; not positive
// when it has one.
func untilOne(w *rate.Limiter, now time.Time) time.Duration {
	return time.Duration((1 - w.TokensAt(now)) / float64(w.Limit()) * float64(time.Second))
}

// full reports whether nothing is missing from ws at now.
func (ws *windows) full(now time.Time) bool {
	for _, w := range ws.buckets {
		if w.TokensAt(now) < float64(w.Burst()) {
			return false
		}
	}
	return true
}

// charge takes a request that is about to go out from the resource's budget
// and answers it (false) when nothing is left. The policy did allow it: its
// line keeps that decision, and an approval it has stays good for the retry.
func (p *Proxy) charge(w http.ResponseWriter, in *inbound) bool {
	if p.cfg.Budget == nil {
		return true
	}
	ok, retryAfter := p.cfg.Budget.Allow(time.Now())
	if !ok {
		in.err = errBudget
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter/time.Second)))
		writeError(w, http.StatusTooManyRequests, ErrorBody{Error: errBudget})
	}
	return ok
}
