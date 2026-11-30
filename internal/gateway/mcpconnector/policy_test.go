package mcpconnector

import (
	"context"
	"encoding/json"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/cedar-policy/cedar-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/gateway"
)

// permitAll is a policy that allows every operation.
const permitAll = `permit (principal, action, resource);`

// policyEnv is the hooks of the sessions of a harness on a compiled test
// snapshot: its PDP decides like the pipeline's session PDP, pins is the
// snapshot's pins, rows the server's pin table that ReportMCPTools writes
// as the server does (a new tool approved, a changed hash blocked).
type policyEnv struct {
	t        *testing.T
	user     uuid.UUID
	resource gateway.Resource
	approver *fakeApprover

	mu        sync.Mutex
	policy    *gateway.Policy
	pins      map[string]gateway.MCPToolPin
	rows      map[string]gateway.MCPToolPin
	reports   [][]gateway.MCPTool
	reportErr error
	denials   []gateway.ApprovalInput
}

// policyHarness is a harness of an upstream with opts whose sessions take
// the hooks of a policyEnv on policies (resource "R" is the session's).
func policyHarness(t *testing.T, opts mcptest.Options, policies string) (*harness, *mcptest.Upstream, *policyEnv) {
	h, up := upstreamHarness(t, opts)
	return h, up, withPolicy(t, h, policies)
}

// withPolicy gives the sessions of h the hooks of a policyEnv on policies.
func withPolicy(t *testing.T, h *harness, policies string) *policyEnv {
	e := &policyEnv{t: t, user: uuid.New(), approver: &fakeApprover{}, pins: map[string]gateway.MCPToolPin{},
		rows: map[string]gateway.MCPToolPin{}}
	e.resource.ID = uuid.New()
	e.setPolicy("v1", policies)
	h.hooks = gateway.SessionHooks{PDP: envPDP{e}, Approver: e.approver, ReportMCPTools: e.report,
		RecordDenial: func(in gateway.ApprovalInput) { e.mu.Lock(); e.denials = append(e.denials, in); e.mu.Unlock() },
		MCPToolPin: func(tool string) (gateway.MCPToolPin, bool) {
			e.mu.Lock()
			defer e.mu.Unlock()
			p, ok := e.pins[tool]
			return p, ok
		}}
	return e
}

// setPolicy compiles a snapshot of version with policies, "R" standing for
// the resource id.
func (e *policyEnv) setPolicy(version, policies string) {
	uid := cedar.NewEntityUID("Werbot::Resource", cedar.String(e.resource.ID.String()))
	ents, err := json.Marshal(cedar.EntityMap{uid: {UID: uid,
		Attributes: cedar.NewRecord(cedar.RecordMap{"name": cedar.String("issues"), "type": cedar.String("mcp")})}})
	require.NoError(e.t, err)
	p, err := gateway.CompilePolicy(&gatewayv1.Snapshot{Version: version, EntitiesJson: ents,
		CedarPolicies: strings.ReplaceAll(policies, `"R"`, `"`+e.resource.ID.String()+`"`),
		Resources:     []*gatewayv1.Resource{{Id: e.resource.ID.String(), Name: "issues", Type: "mcp", ConfigJson: []byte(`{}`)}}})
	require.NoError(e.t, err)
	r, ok := p.Resource("issues")
	require.True(e.t, ok)
	e.mu.Lock()
	e.policy, e.resource = p, r
	e.mu.Unlock()
}

// publish is a new snapshot: the pins become the server's rows.
func (e *policyEnv) publish() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pins = maps.Clone(e.rows)
}

func (e *policyEnv) report(_ context.Context, tools []gateway.MCPTool) ([]gateway.MCPToolPin, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reports = append(e.reports, tools)
	if e.reportErr != nil {
		return nil, e.reportErr
	}
	out := make([]gateway.MCPToolPin, 0, len(tools))
	for _, t := range tools {
		pin := gateway.MCPToolPin{Tool: t.Name, Hash: t.Hash, Status: "approved"}
		if old, ok := e.rows[t.Name]; ok && old.Hash == t.Hash {
			pin.Status = old.Status
		} else if ok {
			pin.Status = "blocked"
		}
		e.rows[t.Name] = pin
		out = append(out, pin)
	}
	return out, nil
}

// reported are the reports so far.
func (e *policyEnv) reported() [][]gateway.MCPTool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.reports)
}

// denied are the denials recorded so far.
func (e *policyEnv) denied() []gateway.ApprovalInput {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.denials)
}

// envPDP decides like the pipeline's session PDP: the base request of the
// session's user and resource with the operation fields of a request.
type envPDP struct{ e *policyEnv }

func (p envPDP) cur() (*gateway.Policy, gateway.AccessRequest) {
	p.e.mu.Lock()
	defer p.e.mu.Unlock()
	return p.e.policy, gateway.AccessRequest{User: gateway.User{ID: p.e.user}, Resource: p.e.resource,
		IP: netip.MustParseAddr("127.0.0.1"), Kind: gateway.KindStream}
}

func (p envPDP) with(r gateway.AccessRequest) (*gateway.Policy, gateway.AccessRequest) {
	pol, b := p.cur()
	b.Action, b.Command, b.Classes, b.ApprovalGranted, b.Tool, b.Args = r.Action, r.Command, r.Classes, r.ApprovalGranted, r.Tool, r.Args
	return pol, b
}

func (p envPDP) Decide(r gateway.AccessRequest) gateway.Decision {
	pol, b := p.with(r)
	return pol.Decide(b)
}

func (p envPDP) Version() string { pol, _ := p.cur(); return pol.Version() }

func (p envPDP) QueryProfile(r gateway.AccessRequest) gateway.QueryProfile {
	pol, b := p.with(r)
	return pol.QueryProfile(b)
}

// fakeApprover answers an approval request of a text with its ticket: a
// new one is pending until approve.
type fakeApprover struct {
	mu      sync.Mutex
	tickets map[string]*gateway.ApprovalTicket
	texts   []string
}

func (a *fakeApprover) RequestApproval(_ context.Context, command string, _, _ []string) (gateway.ApprovalTicket, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.texts = append(a.texts, command)
	if a.tickets == nil {
		a.tickets = map[string]*gateway.ApprovalTicket{}
	}
	t, ok := a.tickets[command]
	if !ok {
		id := "ap-" + strconv.Itoa(len(a.tickets)+1)
		t = &gateway.ApprovalTicket{ID: id, URL: "https://werbot.test/approvals/" + id, Status: "pending"}
		a.tickets[command] = t
	}
	return *t, nil
}

func (a *fakeApprover) approve(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, t := range a.tickets {
		if t.ID == id {
			t.Status = "approved"
		}
	}
}

// requested are the texts of the approval requests so far.
func (a *fakeApprover) requested() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.texts...)
}
