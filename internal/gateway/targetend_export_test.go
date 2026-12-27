package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// TakeConnectors removes the connectors of other packages from the registry and returns
// them by type: the tests of this package have their own.
func TakeConnectors() map[string]Connector {
	connMu.Lock()
	defer connMu.Unlock()
	taken := map[string]Connector{}
	for typ, c := range connRegs {
		if t := reflect.Indirect(reflect.ValueOf(c)).Type(); t.PkgPath() != reflect.TypeFor[Pipeline]().PkgPath() {
			taken[typ] = c
			delete(connRegs, typ)
		}
	}
	connRegs[siteDouble{}.Type()] = siteDouble{webConn{h: theWebHandler}}
	return taken
}

// UseConnector registers c for the test: a child session looks its connector up. It is
// without SessionInputs, as the resource of an EndGateway changes once the session is open.
func UseConnector(t *testing.T, c Connector) {
	t.Helper()
	RegisterConnector(struct{ Connector }{c})
	t.Cleanup(func() {
		connMu.Lock()
		defer connMu.Unlock()
		delete(connRegs, c.Type())
	})
}

// EndGateway is a pipeline for the tests of real connectors in gateway_test. Its sessions
// open on the resource "pg", which then takes the type and config of the test.
type EndGateway struct {
	e  *pipeEnv
	id uuid.UUID

	policies, version string
	edit              func(*gatewayv1.Snapshot)
	typ               string // "" until the session opened
	config            []byte // the config of the test on the port that the session opened
}

// NewEndGateway dials targets with dial; sweep runs its sweeper.
func NewEndGateway(t *testing.T, sweep bool, dial func(ctx context.Context, network, address string) (net.Conn, error)) *EndGateway {
	t.Helper()
	g := &EndGateway{e: newPlainEnv(t), policies: plainPolicies, version: "v1"}
	g.e.m["u2"] = uuid.New()
	g.e.p.dial = dial
	if sweep {
		startSweeper(t, g.e.p)
	}
	return g
}

// snapshot makes the policies and edit the current snapshot, of version v.
func (g *EndGateway) snapshot(t *testing.T, policies, v string, edit func(*gatewayv1.Snapshot)) {
	t.Helper()
	g.policies, g.version, g.edit = policies, v, edit
	g.e.f.setPolicy(g.e.plainSnapshot(t, policies, v, func(s *gatewayv1.Snapshot) {
		if g.typ != "" {
			s.EntitiesJson = bytes.ReplaceAll(s.EntitiesJson, []byte(`"plainstream"`), []byte(strconv.Quote(g.typ)))
			s.Resources[2].Type, s.Resources[2].ConfigJson = g.typ, g.config
		}
		if edit != nil {
			edit(s)
		}
	}))
}

// GrantUntil lets the user in only before end, a full second, as a grant with a time does:
// no other snapshot comes when it is over.
func (g *EndGateway) GrantUntil(t *testing.T, end time.Time) {
	t.Helper()
	at := end.Unix()
	g.snapshot(t, fmt.Sprintf(`permit (principal == Werbot::User::"u1", action, resource) when { context.now < %d };`, at), "v2",
		func(s *gatewayv1.Snapshot) { s.Expirations = []int64{at} })
}

// Run opens a session, lets edit set its client and target, and runs it on c until it ends.
func (g *EndGateway) Run(ctx context.Context, t *testing.T, c Connector, edit func(s *Session)) (done <-chan error) {
	t.Helper()
	s, err := g.e.p.Open(t.Context(), g.e.target(KindStream, "pg:5432"))
	require.NoError(t, err)
	g.id = s.ID
	edit(s)
	var cfg map[string]any
	require.NoError(t, json.Unmarshal(s.Resource.Config, &cfg))
	if cfg["port"] != nil {
		cfg["port"] = 5432
	}
	if cfg["server"] != nil { // of a cluster
		cfg["server"] = "https://10.0.0.5:5432"
	}
	g.config, err = json.Marshal(cfg)
	require.NoError(t, err)
	g.typ = s.Resource.Type
	g.snapshot(t, g.policies, g.version, g.edit)
	ended := make(chan error, 1)
	go func() { ended <- g.e.p.Run(ctx, s, c) }()
	return ended
}

// Ended is the reasons the session ended with, as the server got them.
func (g *EndGateway) Ended() []string { return g.e.f.endsOf(g.id) }

// Terminate ends the session as the server's command does.
func (g *EndGateway) Terminate() { g.End("terminated") }

// End ends the session with reason.
func (g *EndGateway) End(reason string) { g.e.p.active.Terminate(g.id, reason) }

// Child is g for the only child of its session.
func (g *EndGateway) Child(t *testing.T) *EndGateway {
	t.Helper()
	a := g.e.p.active
	a.mu.Lock()
	defer a.mu.Unlock()
	c := *g
	for id := range a.sessions {
		if id != g.id {
			c.id = id
			return &c
		}
	}
	t.Fatal("the session has no child")
	return nil
}

// ForbidExec takes from the user the commands in a cluster, and nothing else, at from, a
// full second. No other snapshot comes then.
func (g *EndGateway) ForbidExec(t *testing.T, from time.Time) {
	t.Helper()
	at := from.Unix()
	g.snapshot(t, fmt.Sprintf(`%s
forbid (principal, action == Werbot::Action::"kubernetes.exec", resource) when { context.now >= %d };`, plainPolicies, at), "v2",
		func(s *gatewayv1.Snapshot) { s.Expirations = []int64{at} })
}

// Hold loses the server, which is held, and lets the minute of the open sessions pass.
func (g *EndGateway) Hold() {
	g.e.f.lose()
	g.e.f.hold()
	g.e.p.checkStale(time.Now().Add(2 * StaleAfter))
}

// Drain stops the gateway as run does, with timeout for the sessions.
func (g *EndGateway) Drain(timeout time.Duration) { g.e.p.drain(timeout) }

// Places is how many places for sessions are taken.
func (g *EndGateway) Places() int { return g.e.p.active.used() }

// Log is what the gateway has logged.
func (g *EndGateway) Log() string { return g.e.log.String() }

// EndCause is a way the gateway ends a running session: Before is set up before it opens,
// Now happens once it runs, and it has ended with Reason after at most After.
type EndCause struct {
	Name, Reason string
	Before, Now  func(t *testing.T, g *EndGateway)
	After        time.Duration
}

// EndCauses are all of them.
func EndCauses() []EndCause {
	snapshot := func(policies, v string, edit func(*gatewayv1.Snapshot)) func(*testing.T, *EndGateway) {
		return func(t *testing.T, g *EndGateway) { t.Helper(); g.snapshot(t, policies, v, edit) }
	}
	return []EndCause{
		{Name: "time of a support access", Reason: "support_access", After: time.Minute,
			Before: func(_ *testing.T, g *EndGateway) {
				g.e.f.with(func(f *fakeControl) { f.accessLeft = time.Minute })
			}},
		{Name: "time of a grant", Reason: "access_revoked", After: time.Minute,
			Before: func(t *testing.T, g *EndGateway) { g.GrantUntil(t, time.Now().Add(time.Minute)) }},
		{Name: "terminate", Reason: "terminated", Now: func(_ *testing.T, g *EndGateway) { g.Terminate() }},
		{Name: "input dropped", Reason: "input_overflow", Now: func(_ *testing.T, g *EndGateway) { g.End("input_overflow") }},
		{Name: "access revoked", Reason: "access_revoked", Now: snapshot(`forbid (principal, action, resource);`, "v2", nil)},
		{Name: "person disabled", Reason: "access_revoked", Now: func(t *testing.T, g *EndGateway) {
			g.snapshot(t, plainPolicies, "v2", func(s *gatewayv1.Snapshot) { s.Members = []*gatewayv1.Member{g.e.member("u2")} })
		}},
		{Name: "resource deleted", Reason: "access_revoked", Now: snapshot(plainPolicies, "v2",
			func(s *gatewayv1.Snapshot) { s.Resources = s.Resources[:2] })},
		{Name: "maximum duration", Reason: "max_duration", After: time.Minute + sweepEvery,
			Before: snapshot(plainPolicies, "v2", withLimits(0, time.Minute))},
		{Name: "idle", Reason: "idle_timeout", After: time.Minute + sweepEvery,
			Before: snapshot(plainPolicies, "v2", withLimits(time.Minute, 0))},
		{Name: "link lost in strict mode", Reason: "policy_stale", After: StaleAfter + 2*sweepEvery,
			Before: snapshot(plainPolicies, "v2", func(s *gatewayv1.Snapshot) { s.LockMode = "strict" }),
			Now:    func(_ *testing.T, g *EndGateway) { g.e.f.lose() }},
		{Name: "gateway removed", Reason: "gateway_removed", Now: func(_ *testing.T, g *EndGateway) { g.e.p.instanceRemoved() }},
		{Name: "shutdown", Reason: "gateway_shutdown", Now: func(_ *testing.T, g *EndGateway) { g.e.p.active.cancelAll(causeShutdown) }},
	}
}
