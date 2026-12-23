package kubeproxy

import (
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// shortEvery is the least time between two lines about a budget that is used up.
const shortEvery = time.Minute

// heldWatch shows a budget to the operator of the gateway.
type heldWatch struct {
	to atomic.Pointer[heldSeries] // nil: nobody looks

	mu   sync.Mutex
	live map[*share]struct{} // those that hold some of it
	said time.Time           // when the last line was
}

type heldSeries struct {
	held  *metrics.Gauge
	waits *metrics.Counter
	log   *slog.Logger
}

// seriesNames are the names of the metrics of a budget and what they say.
type seriesNames struct {
	used, about  string // the gauge
	short, times string // the counter
}

var heldNames = seriesNames{
	used:  "werbot_gateway_kubernetes_held_bytes",
	about: "Unread data of exec and attach in the memory all commands share, beside the part each has of its own.",
	short: "werbot_gateway_kubernetes_held_waits_total",
	times: "Times a frame of exec or attach waited because that memory was used up.",
}

// observe shows b in reg and log from now on. Each session calls it with those of the
// gateway, of which a process has one: with another registry while something is held, the
// gauges of both would be wrong for good.
func (b *budget) observe(reg *metrics.Registry, log *slog.Logger, n seriesNames) {
	if reg == nil || log == nil {
		return
	}
	b.watch.to.Store(&heldSeries{held: reg.Gauge(n.used, n.about), waits: reg.Counter(n.short, n.times), log: log})
}

func (w *heldWatch) add(n int64) {
	if to := w.to.Load(); to != nil {
		to.held.Add(n)
	}
}

func (w *heldWatch) join(s *share) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.live == nil {
		w.live = map[*share]struct{}{}
	}
	w.live[s] = struct{}{}
}

func (w *heldWatch) leave(s *share) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.live, s)
}

// short notes that a frame waits for b, and says once in shortEvery which resource holds
// most of it.
func (b *budget) short() {
	to := b.watch.to.Load()
	if to == nil {
		return
	}
	to.waits.Inc()
	live := b.watch.due()
	if live == nil {
		return
	}
	of, most := largest(live)
	to.log.Warn("kubernetes: the memory for unread data of exec and attach is used up, commands wait until it is read",
		"held_bytes", b.used.Load(), "limit_bytes", b.limit, "resource_id", of.ID, "resource", of.Name, "resource_bytes", most)
}

// due are the shares of a line that is to be written now; nil: none is.
func (w *heldWatch) due() []*share {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.said.IsZero() && time.Since(w.said) < shortEvery {
		return nil
	}
	w.said = time.Now()
	return slices.AppendSeq([]*share{}, maps.Keys(w.live)) // a copy: a share locks itself before it joins
}

// largest is the resource whose commands hold most, and how much.
func largest(live []*share) (of gateway.Resource, most int64) {
	sums := map[uuid.UUID]int64{}
	for _, s := range live {
		s.mu.Lock()
		held, r := overFree(s.held), s.of
		s.mu.Unlock()
		if r == nil {
			continue
		}
		if sums[r.ID] += held; sums[r.ID] > most {
			of, most = *r, sums[r.ID]
		}
	}
	return of, most
}
