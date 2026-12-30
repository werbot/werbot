package gateway

import (
	"context"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
)

const (
	// ResourceCheckInterval is the time between two checks of a resource that is ok
	// and does not change; one that is not ok is checked in every pass.
	ResourceCheckInterval = 10 * time.Minute
	// ResourceCheckTimeout bounds one check, the credential call included.
	ResourceCheckTimeout  = 30 * time.Second
	resourceCheckParallel = 2 // concurrent checks, beside the probes and the readonly checks
)

// Bounds of what a heartbeat says of one check. A heartbeat of maxHealth results
// fits the server's read limit while the warnings and the version of each take at
// most maxCheckBytes.
const (
	maxWarnings   = 16
	maxCheckText  = 64
	maxCheckBytes = 600
)

// ResourceCheck is what a ResourceChecker found: whether sessions can work, else
// Error; Warnings for the administrator; the Version of the target.
type ResourceCheck struct {
	OK       bool
	Error    string
	Warnings []string
	Version  string
}

// ResourceCheckInput is what a check may use. Primary is empty for a resource
// without a credential. Dial is the pipeline's guarded dialer. PodIdentity is that
// of Session.
type ResourceCheckInput struct {
	Primary     Secret
	Dial        func(ctx context.Context, network, address string) (net.Conn, error)
	PodIdentity bool
}

// ResourceChecker is an optional Connector interface of a type with connector.Type
// PrimaryCheck: beside the probe of every pass, the health prober lets it check
// with the primary credential whether the gateway has the rights that sessions
// need. The resource is ok when its probe and its last check are.
type ResourceChecker interface {
	CheckResource(ctx context.Context, r Resource, in ResourceCheckInput) ResourceCheck
}

// doneCheck is the last check of a resource: its result at the version of the
// resource and its credential, and when it ended.
type doneCheck struct {
	ResourceCheck
	version int64
	at      time.Time
}

// resourceChecks runs the checks of the resources this instance probes, in the
// background, at most resourceCheckParallel at a time, and keeps the last result of
// each: the server stores what the latest heartbeat says, so every one repeats it.
type resourceChecks struct {
	cred        func(ctx context.Context, resourceID uuid.UUID, configVersion int64, slot string) (Secret, int64, error)
	resolve     func(ctx context.Context, secs []Secret) ([]Secret, int, error)
	dial        func(ctx context.Context, network, address string) (net.Conn, error)
	podIdentity bool
	panics      *metrics.Counter // the pipeline sets it
	sem         chan struct{}

	mu      sync.Mutex
	running map[uuid.UUID]bool
	last    map[uuid.UUID]doneCheck
	fresh   map[uuid.UUID]bool // the last check is in no heartbeat yet
}

// newResourceChecks gets the credentials through cred and their references resolved
// through resolve.
func newResourceChecks(cred func(context.Context, uuid.UUID, int64, string) (Secret, int64, error),
	resolve func(context.Context, []Secret) ([]Secret, int, error),
	dial func(context.Context, string, string) (net.Conn, error), podIdentity bool,
) *resourceChecks {
	return &resourceChecks{cred: cred, resolve: resolve, dial: dial, podIdentity: podIdentity, sem: make(chan struct{}, resourceCheckParallel),
		running: map[uuid.UUID]bool{}, last: map[uuid.UUID]doneCheck{}, fresh: map[uuid.UUID]bool{}}
}

// start checks r in the background when its connector is a ResourceChecker and no
// check of r runs. ctx ends the check.
func (c *resourceChecks) start(ctx context.Context, r Resource) {
	conn, _ := LookupConnector(r.Type)
	rc, ok := conn.(ResourceChecker)
	if c == nil || !ok || !c.reserve(r.ID) {
		return
	}
	go c.run(ctx, r, rc)
}

func (c *resourceChecks) reserve(id uuid.UUID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running[id] {
		return false
	}
	c.running[id] = true
	return true
}

func (c *resourceChecks) release(id uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.running, id)
}

// run checks r unless the last check still holds (checked). The checks wait for sem in
// the order they came, each resource once, so targets that hang delay others by one
// turn only.
// Every pass asks for the credential, because only its answer tells a new one: the
// snapshot does not. A server that refuses it, as an older one does, says nothing
// about the resource: the last result stays, and the next pass asks again. Without
// the value of a reference no session can start: that is a result.
func (c *resourceChecks) run(ctx context.Context, r Resource, rc ResourceChecker) {
	defer c.release(r.ID)
	defer recoverCheck(c.panics, r.ID, func() { c.record(r.ID, doneCheck{ResourceCheck: ResourceCheck{Error: checkPanicked}, at: time.Now()}) })
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() { <-c.sem }()
	cctx, cancel := context.WithTimeout(ctx, ResourceCheckTimeout)
	defer cancel()
	primary, version, err := c.primary(cctx, r)
	if err != nil {
		slog.WarnContext(ctx, "gateway: resource check skipped", "resource_id", r.ID, "error", err)
		return
	}
	if c.checked(r.ID, version) {
		return
	}
	res := ResourceCheck{Error: primaryUnavailable}
	if secs, _, err := c.resolve(cctx, []Secret{primary}); err != nil {
		slog.WarnContext(ctx, "gateway: resource check without primary credential", "resource_id", r.ID, "error", err)
	} else {
		primary = secs[0]
		res = rc.CheckResource(cctx, r, ResourceCheckInput{Primary: primary, Dial: c.dial, PodIdentity: c.podIdentity})
	}
	if ctx.Err() == nil { // a stopped gateway reports nothing
		c.record(r.ID, doneCheck{ResourceCheck: res.bounded(primary), version: version, at: time.Now()})
	}
}

// primary is the primary credential of r and the version of both; empty when r has
// none.
func (c *resourceChecks) primary(ctx context.Context, r Resource) (Secret, int64, error) {
	sec, version, err := c.cred(ctx, r.ID, r.ConfigVersion, slotPrimary)
	if connect.CodeOf(err) == connect.CodeNotFound {
		return Secret{}, r.ConfigVersion, nil
	}
	return sec, version, err
}

// checked reports whether the last check of resource id holds for version: it was ok
// within ResourceCheckInterval.
func (c *resourceChecks) checked(id uuid.UUID, version int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	last, ok := c.last[id]
	return ok && last.OK && last.version == version && time.Since(last.at) < ResourceCheckInterval
}

func (c *resourceChecks) record(id uuid.UUID, d doneCheck) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last[id], c.fresh[id] = d, true
}

// keep drops the results of every resource but those of mine.
func (c *resourceChecks) keep(mine []probeTarget) {
	if c == nil {
		return
	}
	gone := func(id uuid.UUID) bool {
		return !slices.ContainsFunc(mine, func(t probeTarget) bool { return t.id == id })
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	maps.DeleteFunc(c.last, func(id uuid.UUID, _ doneCheck) bool { return gone(id) })
	maps.DeleteFunc(c.fresh, func(id uuid.UUID, _ bool) bool { return gone(id) })
}

// attach adds the last check of resource id, if any, to its probe result h.
func (c *resourceChecks) attach(id uuid.UUID, h *gatewayv1.ResourceHealth) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	last, ok := c.last[id]
	if !ok {
		return
	}
	h.Warnings, h.Version = last.Warnings, last.Version
	if h.Ok && !last.OK {
		h.Ok, h.Error = false, last.Error
	}
	delete(c.fresh, id)
}

// waiting lists the resources whose last check is in no heartbeat yet.
func (c *resourceChecks) waiting() []uuid.UUID {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Collect(maps.Keys(c.fresh))
}

// bounded is r as a heartbeat carries it, without primary.
func (r ResourceCheck) bounded(primary Secret) ResourceCheck {
	out := ResourceCheck{OK: r.OK, Error: checkText(r.Error, primary, maxHealthError), Version: checkText(r.Version, primary, maxCheckText)}
	const field = 2 // the tag and the length of a string in the message
	left := maxCheckBytes - field - len(out.Version)
	for _, w := range r.Warnings {
		if w = checkText(w, primary, maxCheckText); w == "" {
			continue
		}
		if left -= field + len(w); left < 0 || len(out.Warnings) == maxWarnings {
			break
		}
		out.Warnings = append(out.Warnings, w)
	}
	return out
}

// checkText is s, which may come from the target, as at most n bytes of printable
// characters without primary. protobuf refuses the whole heartbeat for one string
// that is not UTF-8. The credential goes after the characters that could split it
// and before the cut, which could leave a part of it.
func checkText(s string, primary Secret, n int) string {
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	return TruncateUTF8(primary.Redact(s), n)
}
