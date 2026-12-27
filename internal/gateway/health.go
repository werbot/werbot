package gateway

import (
	"cmp"
	"context"
	"errors"
	"hash/fnv"
	"log/slog"
	"math/rand/v2"
	"net"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway/secrets"
	"github.com/werbot/werbot/internal/platform/metrics"
)

const (
	probersPerResource = 2                // instances that probe one resource
	healthEvery        = 60 * time.Second // ±healthJitter
	healthJitter       = 0.2
	healthRetry        = time.Second // pause while no snapshot has arrived
	probeTimeout       = 5 * time.Second
	probeParallel      = 8    // concurrent dials
	maxHealth          = 1000 // max_items of Heartbeat.health; the rest waits for the next one
	maxHealthError     = 100  // max_bytes of ResourceHealth.error
)

// probers returns the n instances that probe a resource: those with the highest
// FNV-64a of resource id || instance id (rendezvous hashing), so a change in the
// pool moves only the resources of the instances that came or went.
func probers(resourceID uuid.UUID, instances []uuid.UUID, n int) []uuid.UUID {
	score := func(id uuid.UUID) uint64 {
		h := fnv.New64a()
		_, _ = h.Write(resourceID[:])
		_, _ = h.Write(id[:])
		return h.Sum64()
	}
	out := slices.Clone(instances)
	slices.SortFunc(out, func(a, b uuid.UUID) int {
		if sa, sb := score(a), score(b); sa != sb { // highest first
			return -cmp.Compare(sa, sb)
		}
		return slices.Compare(a[:], b[:])
	})
	return out[:min(n, len(out))]
}

// healthResult is the outcome of one resource check.
type healthResult struct {
	ok  bool
	err string
}

// prober checks the targets of the pool resources this instance is a prober of
// (TCP, or the type's Prober) and keeps the latest result of each until the
// next heartbeat takes them.
type prober struct {
	policy func() *Policy
	dial   func(ctx context.Context, addr string) error
	// probeDial is the guarded dialer a type's Prober gets; the pipeline sets it.
	probeDial   func(ctx context.Context, network, address string) (net.Conn, error)
	guard       localGuard        // the check of Open; the pipeline sets it
	log         *slog.Logger      // names the resources guard refuses; the pipeline sets it
	podIdentity bool              // Config.podIdentity; the pipeline sets it
	readonly    *readonlyChecks   // checks of agent_readonly credentials; the pipeline sets it
	checks      *resourceChecks   // checks of the types with a ResourceChecker; the pipeline sets it
	stores      *secrets.Resolver // the secret stores the resources use; the pipeline sets it
	ok          *metrics.Counter
	fail        *metrics.Counter
	panics      *metrics.Counter

	mu      sync.Mutex
	pending map[uuid.UUID]*gatewayv1.ResourceHealth
	latest  map[uuid.UUID]*gatewayv1.ResourceHealth // the results of the last pass
}

func newProber(policy func() *Policy, dial func(ctx context.Context, addr string) error, reg *metrics.Registry) *prober {
	const help = "Resource health checks by result."
	return &prober{
		policy: policy, dial: dial,
		ok:      reg.Counter("werbot_gateway_health_checks_total", help, "result", "ok"),
		fail:    reg.Counter("werbot_gateway_health_checks_total", help, "result", "fail"),
		panics:  panicCounter(reg),
		pending: map[uuid.UUID]*gatewayv1.ResourceHealth{},
	}
}

// tcpProbe is the real dial of a probe: a connect through dial (Session.Dial, so
// the deny-local control applies), closed at once.
func tcpProbe(dial func(ctx context.Context, network, address string) (net.Conn, error)) func(context.Context, string) error {
	return func(ctx context.Context, addr string) error {
		c, err := dial(ctx, "tcp", addr)
		if err == nil {
			_ = c.Close()
		}
		return err
	}
}

// run checks right away, then every healthEvery ±20 %, until ctx ends. self is
// this instance; instances is the pool (empty until the server sent it: self alone).
func (h *prober) run(ctx context.Context, self uuid.UUID, instances func() []uuid.UUID) {
	for {
		d := healthRetry
		if h.pass(ctx, self, instances()) {
			d = time.Duration(float64(healthEvery) * (1 + healthJitter*(2*rand.Float64()-1))) //nolint:gosec // jitter, not security
		}
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// probeTarget is a resource this instance checks; probe is the Prober of its
// type, nil for the TCP probe.
type probeTarget struct {
	id    uuid.UUID
	host  string
	ports []uint16
	res   Resource
	probe Prober
}

// proberOf is the Prober of the connector of typ; nil when it has none.
func proberOf(typ string) Prober {
	c, _ := LookupConnector(typ)
	pr, _ := c.(Prober)
	return pr
}

// pass checks the resources of the snapshot this instance is a prober of, at most
// probeParallel at a time, then the secret stores they use, and queues every result.
// It reports false when there is no snapshot yet.
func (h *prober) pass(ctx context.Context, self uuid.UUID, pool []uuid.UUID) bool {
	pol := h.policy()
	if pol == nil {
		return false
	}
	if len(pool) == 0 {
		pool = []uuid.UUID{self}
	}
	var mine []probeTarget
	for _, r := range pol.resources {
		ep, ok, err := r.Endpoint()
		if err != nil || !ok || ep.NoHealth || ep.Host == "" || !slices.Contains(probers(r.ID, pool, probersPerResource), self) {
			continue
		}
		t := probeTarget{id: r.ID, host: ep.Host, res: r, probe: proberOf(r.Type)}
		for _, p := range ep.Ports {
			t.ports = append(t.ports, p.Port)
		}
		mine = append(mine, t)
	}
	h.readonly.keep(mine)
	h.checks.keep(mine)
	results := make([]healthResult, len(mine))
	sem := make(chan struct{}, probeParallel)
	var wg sync.WaitGroup
	for i, t := range mine {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = h.check(ctx, t)
		})
	}
	wg.Wait()
	h.storeHealth(ctx, mine, results)
	if ctx.Err() == nil { // a canceled pass reports nothing
		h.record(mine, results)
	}
	return true
}

// check starts the agent_readonly check of the resource when one is due, applies
// the host guard as Open does, then probes the resource and, when it answers, starts
// the resource check: a target that does not answer would hold a slot of the checks
// for nothing.
func (h *prober) check(ctx context.Context, t probeTarget) healthResult {
	h.readonly.start(ctx, t.res)
	gctx, cancel := context.WithTimeout(ctx, probeTimeout)
	err := h.guard.allowHost(gctx, t.host)
	cancel()
	if err != nil {
		return failed(err)
	}
	res := h.probe(ctx, t)
	if res.ok {
		h.checks.start(ctx, t.res)
	}
	return res
}

// probe runs the Prober of the type or else connects to the first port of
// each range; the result is ok when all succeed, else the error of the first
// that failed. The text is cut to the server's bound and holds only what the
// probe reported: no credentials. A panic of it fails this probe only.
func (h *prober) probe(ctx context.Context, t probeTarget) (res healthResult) {
	defer recoverCheck(h.panics, t.id, func() { res = healthResult{err: checkPanicked} })
	if t.probe != nil {
		cctx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		if h.podIdentity {
			cctx = WithPodIdentity(cctx)
		}
		if err := t.probe.Probe(cctx, t.res, h.probeDial); err != nil {
			return failed(err)
		}
		return healthResult{ok: true}
	}
	for _, port := range t.ports {
		cctx, cancel := context.WithTimeout(ctx, probeTimeout)
		err := h.dial(cctx, net.JoinHostPort(t.host, strconv.Itoa(int(port))))
		cancel()
		if err != nil {
			return failed(err)
		}
	}
	return healthResult{ok: true}
}

// failed is the result of a check that ended with err. A refusal of the host
// guard names the setting, never the address.
func failed(err error) healthResult {
	if errors.Is(err, errLocalTarget) {
		return healthResult{err: localTargetHealth}
	}
	return healthResult{err: TruncateUTF8(err.Error(), maxHealthError)}
}

// record counts the results and queues each, replacing an earlier one the heartbeat
// has not taken: the server counts only results younger than 3 minutes, so every pass
// reports every resource. A resource the host guard refuses is logged when the pass
// before did not refuse it.
func (h *prober) record(mine []probeTarget, results []healthResult) {
	now := timestamppb.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	last := h.latest
	h.latest = make(map[uuid.UUID]*gatewayv1.ResourceHealth, len(mine))
	for i, t := range mine {
		r := results[i]
		if r.ok {
			h.ok.Inc()
		} else {
			h.fail.Inc()
		}
		h.pending[t.id] = &gatewayv1.ResourceHealth{ResourceId: t.id.String(), Ok: r.ok, Error: r.err, CheckedAt: now}
		h.latest[t.id] = h.pending[t.id]
		if r.err == localTargetHealth && last[t.id].GetError() != localTargetHealth {
			h.log.Warn("gateway: resource does not open, its target is on the server's own host or its database host; WERBOT_LOCAL_POOL_ALLOW_LOOPBACK=true opens such targets",
				"resource", t.res.Name, "resource_id", t.id, "type", t.res.Type)
		}
	}
}

// take returns up to maxHealth queued results, each with the agent_readonly
// check of its resource that finished since and its last resource check, and drops
// them from the queue. A check that finished without a queued result goes with the
// latest result of its resource.
func (h *prober) take() []*gatewayv1.ResourceHealth {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []*gatewayv1.ResourceHealth
	for id, r := range h.pending {
		if len(out) == maxHealth {
			return out
		}
		out = append(out, h.withChecks(id, r))
		delete(h.pending, id)
	}
	for _, waiting := range []func() []uuid.UUID{h.readonly.waiting, h.checks.waiting} {
		for _, id := range waiting() {
			if r, ok := h.latest[id]; ok && len(out) < maxHealth {
				out = append(out, h.withChecks(id, r))
			}
		}
	}
	return out
}

// withChecks is a copy of the probe result r with the checks of its resource: r
// goes again with later ones.
func (h *prober) withChecks(id uuid.UUID, r *gatewayv1.ResourceHealth) *gatewayv1.ResourceHealth {
	r = &gatewayv1.ResourceHealth{ResourceId: r.GetResourceId(), Ok: r.GetOk(), Error: r.GetError(), CheckedAt: r.GetCheckedAt()}
	h.readonly.attach(id, r)
	h.checks.attach(id, r)
	return r
}

// requeue gives back the agent_readonly checks of hs, which did not reach
// the server; the next pass sends the probe results again anyway.
func (h *prober) requeue(hs []*gatewayv1.ResourceHealth) {
	for _, r := range hs {
		h.readonly.requeue(r)
	}
}
