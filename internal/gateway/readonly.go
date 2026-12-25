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

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// Results of a ReadonlyChecker.
const (
	ReadonlyOK       = "ok"
	ReadonlyHasWrite = "has_write"
	ReadonlyError    = "error"
)

// The credential slots GetProbeCredential reveals for a check.
const (
	slotAgentReadonly = "agent_readonly"
	slotPrimary       = "primary" // only for a type with connector.Type ReadonlyPrimary or PrimaryCheck
)

const (
	readonlyRecheck   = 10 * time.Minute // a checked status is checked again after this
	readonlyTimeout   = 30 * time.Second // one check, the credential call included
	readonlyParallel  = 2                // concurrent checks, beside the probeParallel probes
	maxReadonlyDetail = 512              // max_bytes of ResourceHealth.agent_readonly_detail
)

// primaryUnavailable is the error of a check that needs the primary credential and
// cannot get it.
const primaryUnavailable = "primary credential unavailable"

// MaxReadonlyFindings is how many findings a has_write detail lists.
const MaxReadonlyFindings = 5

// ReadonlyResult is the CheckReadonly answer of a check that found findings
// or failed with err: error with err's text without the agent credential,
// has_write with the first MaxReadonlyFindings findings, else ok.
func ReadonlyResult(findings []string, err error, agent Secret) (status, detail string) {
	switch {
	case err != nil:
		return ReadonlyError, agent.Redact(err.Error())
	case len(findings) > 0:
		return ReadonlyHasWrite, strings.Join(findings[:min(len(findings), MaxReadonlyFindings)], "; ")
	}
	return ReadonlyOK, ""
}

// ReadonlyChecker is an optional Connector interface of database types: the
// health prober calls CheckReadonly with the agent_readonly credential
// (agent), the primary credential for a type with connector.Type
// ReadonlyPrimary (else empty) and the pipeline's guarded dialer.
// status is ok only when the credential can write nothing it can reach,
// has_write with up to five findings in detail, else error; detail holds no
// credential.
type ReadonlyChecker interface {
	CheckReadonly(ctx context.Context, r Resource, primary, agent Secret,
		dial func(ctx context.Context, network, address string) (net.Conn, error)) (status, detail string)
}

// readonlyCheck is the result of one check: its status and detail at the
// check version of the credential, and when it ended.
type readonlyCheck struct {
	status, detail string
	version        int64
	at             time.Time
}

// readonlyChecks runs the agent_readonly checks of the resources this
// instance probes, in the background, at most readonlyParallel at a time, and
// keeps each result until the heartbeat takes it.
type readonlyChecks struct {
	cred    func(ctx context.Context, resourceID uuid.UUID, configVersion int64, slot string) (Secret, int64, error)
	resolve func(ctx context.Context, secs []Secret) ([]Secret, int, error)
	dial    func(ctx context.Context, network, address string) (net.Conn, error)
	counts  map[string]*metrics.Counter
	panics  *metrics.Counter
	sem     chan struct{}

	mu      sync.Mutex
	running map[uuid.UUID]bool
	last    map[uuid.UUID]readonlyCheck // the latest check of each resource
	results map[uuid.UUID]readonlyCheck // the checks the heartbeat has not taken
}

// newReadonlyChecks gets the credentials of a check through cred and their
// references resolved through resolve (nil: credentials without references).
func newReadonlyChecks(cred func(context.Context, uuid.UUID, int64, string) (Secret, int64, error),
	resolve func(context.Context, []Secret) ([]Secret, int, error),
	dial func(context.Context, string, string) (net.Conn, error), reg *metrics.Registry,
) *readonlyChecks {
	const help = "Checks of agent_readonly credentials by result."
	if resolve == nil {
		resolve = func(_ context.Context, secs []Secret) ([]Secret, int, error) { return secs, -1, nil }
	}
	c := &readonlyChecks{cred: cred, resolve: resolve, dial: dial, counts: map[string]*metrics.Counter{}, panics: panicCounter(reg), sem: make(chan struct{}, readonlyParallel),
		running: map[uuid.UUID]bool{}, last: map[uuid.UUID]readonlyCheck{}, results: map[uuid.UUID]readonlyCheck{}}
	for _, s := range []string{ReadonlyOK, ReadonlyHasWrite, ReadonlyError} {
		c.counts[s] = reg.Counter("werbot_gateway_agent_readonly_checks_total", help, "result", s)
	}
	return c
}

// readonlyCheckerOf is the ReadonlyChecker of the connector of typ; nil when it has none.
func readonlyCheckerOf(typ string) ReadonlyChecker {
	c, _ := LookupConnector(typ)
	rc, _ := c.(ReadonlyChecker)
	return rc
}

// start checks r in the background when a check is due: r has an
// agent_readonly credential, its type a ReadonlyChecker, and r is pending or
// its latest check is readonlyRecheck old. ctx ends the check.
func (c *readonlyChecks) start(ctx context.Context, r Resource) {
	if c == nil || r.AgentReadonly == "" || r.AgentReadonly == "none" {
		return
	}
	rc := readonlyCheckerOf(r.Type)
	if rc == nil || !c.reserve(r) {
		return
	}
	go c.run(ctx, r, rc)
}

// reserve marks a due check of r as running.
func (c *readonlyChecks) reserve(r Resource) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	last, seen := c.last[r.ID]
	if c.running[r.ID] || (seen && r.AgentReadonly != "pending" && time.Since(last.at) < readonlyRecheck) {
		return false
	}
	c.running[r.ID] = true
	return true
}

// run gets the credential for the configuration of the snapshot and checks
// it, unless this check version was checked within readonlyRecheck. A
// credential error (its reference included) is retried on the next pass; a
// stopped ctx reports nothing.
func (c *readonlyChecks) run(ctx context.Context, r Resource, rc ReadonlyChecker) {
	defer c.release(r.ID)
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() { <-c.sem }()
	cctx, cancel := context.WithTimeout(ctx, readonlyTimeout)
	defer cancel()
	agent, version, err := c.cred(cctx, r.ID, r.ConfigVersion, slotAgentReadonly)
	if err != nil {
		slog.WarnContext(ctx, "gateway: agent_readonly check skipped", "resource_id", r.ID, "error", err)
		return
	}
	if c.checked(r.ID, version) {
		return
	}
	status, detail, ok := c.check(cctx, r, rc, agent)
	if !ok || ctx.Err() != nil {
		return
	}
	if status != ReadonlyOK && status != ReadonlyHasWrite { // any other answer fails closed
		status = ReadonlyError
	}
	c.record(r.ID, readonlyCheck{status: status, detail: TruncateUTF8(detail, maxReadonlyDetail), version: version, at: time.Now()})
}

// check runs rc with agent and, for a type whose check reads it
// (ReadonlyPrimary), the primary credential of the same configuration,
// their references resolved in one ResolveAll; a primary the server does not
// give or that does not resolve is error without a check, an agent
// credential that does not resolve no check (ok false). detail holds neither
// credential. A panic of rc is an error of this check only.
func (c *readonlyChecks) check(ctx context.Context, r Resource, rc ReadonlyChecker, agent Secret) (status, detail string, ok bool) {
	defer recoverCheck(c.panics, r.ID, func() { status, detail, ok = ReadonlyError, checkPanicked, true })
	secs := []Secret{agent, {}}
	if t, _ := connector.Lookup(r.Type); t.ReadonlyPrimary {
		var err error
		if secs[1], _, err = c.cred(ctx, r.ID, r.ConfigVersion, slotPrimary); err != nil {
			slog.WarnContext(ctx, "gateway: agent_readonly check without primary credential", "resource_id", r.ID, "error", err)
			return ReadonlyError, primaryUnavailable, true
		}
	}
	secs, failed, err := c.resolve(ctx, secs)
	switch {
	case err != nil && failed == 0:
		slog.WarnContext(ctx, "gateway: agent_readonly check skipped", "resource_id", r.ID, "error", err)
		return "", "", false
	case err != nil:
		slog.WarnContext(ctx, "gateway: agent_readonly check without primary credential", "resource_id", r.ID, "error", err)
		return ReadonlyError, primaryUnavailable, true
	}
	agent, primary := secs[0], secs[1]
	status, detail = rc.CheckReadonly(ctx, r, primary, agent, c.dial)
	return status, primary.Redact(agent.Redact(detail)), true
}

// checked reports whether version of resource id was checked within
// readonlyRecheck and its result left with a heartbeat.
func (c *readonlyChecks) checked(id uuid.UUID, version int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	last, seen := c.last[id]
	_, waiting := c.results[id]
	return seen && !waiting && last.version == version && time.Since(last.at) < readonlyRecheck
}

func (c *readonlyChecks) record(id uuid.UUID, res readonlyCheck) {
	c.counts[res.status].Inc()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last[id], c.results[id] = res, res
}

func (c *readonlyChecks) release(id uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.running, id)
}

// keep drops the state of every resource but those of mine: deleted ones and
// those other instances probe now.
func (c *readonlyChecks) keep(mine []probeTarget) {
	if c == nil {
		return
	}
	ids := make(map[uuid.UUID]bool, len(mine))
	for _, t := range mine {
		ids[t.id] = true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.last {
		if !ids[id] {
			delete(c.last, id)
		}
	}
	for id := range c.results {
		if !ids[id] {
			delete(c.results, id)
		}
	}
}

// attach moves the check result of resource id, if any, into h.
func (c *readonlyChecks) attach(id uuid.UUID, h *gatewayv1.ResourceHealth) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if res, ok := c.results[id]; ok {
		h.AgentReadonlyStatus, h.AgentReadonlyDetail, h.AgentReadonlyVersion = res.status, res.detail, res.version
		h.AgentReadonlyCheckedAt = timestamppb.New(res.at)
		delete(c.results, id)
	}
}

// waiting lists the resources with a result no heartbeat has taken.
func (c *readonlyChecks) waiting() []uuid.UUID {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Collect(maps.Keys(c.results))
}

// requeue gives back the check result of h that did not reach the server,
// unless a newer check of the resource replaced it or the instance no longer
// probes the resource.
func (c *readonlyChecks) requeue(h *gatewayv1.ResourceHealth) {
	id, err := uuid.Parse(h.GetResourceId())
	if c == nil || err != nil || h.GetAgentReadonlyStatus() == "" {
		return
	}
	at := h.GetAgentReadonlyCheckedAt().AsTime()
	c.mu.Lock()
	defer c.mu.Unlock()
	if last, ok := c.last[id]; ok && !last.at.After(at) {
		c.results[id] = readonlyCheck{status: h.GetAgentReadonlyStatus(), detail: h.GetAgentReadonlyDetail(),
			version: h.GetAgentReadonlyVersion(), at: at}
	}
}
