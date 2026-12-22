package app

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector/site/presets"
	"github.com/werbot/werbot/internal/e2e/cloudapi"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/httpproxy"
	"github.com/werbot/werbot/internal/gateway/siteconnector"
	"github.com/werbot/werbot/internal/mcpserver"
)

// httpToolStand is the tool http_request over stream sessions of a real
// connector to one resource, with a fake policy and fake approvals: an agent
// reads, a write needs an approval and any other class is denied.
type httpToolStand struct {
	*mcpClient
	resource gateway.Resource
	sessions sync.WaitGroup
	mu       sync.Mutex
	requests []*werbotv1.AccessRequest
}

// newHTTPToolStand runs the tools server over c for resource r; every session
// injects secret.
func newHTTPToolStand(t *testing.T, c gateway.Connector, r gateway.Resource, secret gateway.Secret) *httpToolStand {
	t.Helper()
	s := &httpToolStand{resource: r}
	t.Cleanup(s.sessions.Wait) // after the pool below has closed their streams
	warm := mcpserver.NewWarmPool(func(context.Context, string) (net.Conn, error) { return s.stream(t, c, secret), nil }, mcpserver.WarmIdle)
	t.Cleanup(func() { assert.NoError(t, warm.Close()) })
	run := uuid.New()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := mcpserver.NewServer(toolBackend{api: mcpserver.AgentAPI{Resources: s, Requests: toolRequests{s: s}, Agents: toolCalls{}}}, mcpserver.ServerOptions{Warm: warm,
		BeforeCall: func(ctx context.Context, _ mcpserver.RunRequest) (context.Context, error) {
			return mcpserver.WithRun(ctx, run), nil
		}}).Connect(t.Context(), st, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "1.0"}, nil).Connect(t.Context(), ct, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close() })
	s.mcpClient = &mcpClient{cs: cs}
	return s
}

// stream opens an agent's session of c and returns the client's end.
func (s *httpToolStand) stream(t *testing.T, c gateway.Connector, secret gateway.Secret) net.Conn {
	pdp := &connectortest.PDP{Rule: func(r gateway.AccessRequest) gateway.Decision {
		switch {
		case slices.Equal(r.Classes, []string{"read"}) || slices.Equal(r.Classes, []string{"write"}) && r.ApprovalGranted:
			return gateway.Decision{Allow: true}
		case slices.Equal(r.Classes, []string{"write"}):
			return gateway.Decision{Obligations: []string{gateway.ObligationApproval}}
		}
		return gateway.Decision{}
	}}
	front, client := net.Pipe()
	ses := &gateway.Session{ID: uuid.New(), Kind: gateway.KindStream, User: gateway.User{ID: uuid.New(), Login: "alice"}, Resource: s.resource,
		Secret: secret, Stream: front, ClientIP: netip.MustParseAddr("192.0.2.1"), Recording: gateway.NopRecording(uuid.Nil, 0, 0, ""),
		Dial: new(net.Dialer).DialContext}
	ctx := gateway.WithHooks(context.WithoutCancel(t.Context()), gateway.SessionHooks{PDP: pdp, Approver: s,
		Limits: &gateway.AgentLimits{MaxQueries: 1000, MaxResultBytes: 1 << 20}})
	s.sessions.Go(func() { assert.NoError(t, c.Serve(ctx, ses)) })
	return client
}

// RequestApproval is the open request for command, a new pending one at first.
func (s *httpToolStand) RequestApproval(_ context.Context, command string, classes, _ []string) (gateway.ApprovalTicket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.requests, func(r *werbotv1.AccessRequest) bool { return r.GetCommand() == command })
	if i < 0 {
		i = len(s.requests)
		id := uuid.NewString()
		s.requests = append(s.requests, &werbotv1.AccessRequest{Id: id, Url: "https://werbot.example.test/requests?id=" + id,
			Kind: "command", ResourceName: s.resource.Name, Command: command, Classes: classes, Status: "pending"})
	}
	r := s.requests[i]
	return gateway.ApprovalTicket{ID: r.GetId(), URL: r.GetUrl(), Status: r.GetStatus()}, nil
}

// approveAll approves every request.
func (s *httpToolStand) approveAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.requests {
		r.Status = "approved"
	}
}

func (s *httpToolStand) ListAccessibleResources(context.Context, *connect.Request[werbotv1.ListAccessibleResourcesRequest]) (*connect.Response[werbotv1.ListAccessibleResourcesResponse], error) {
	return connect.NewResponse(&werbotv1.ListAccessibleResourcesResponse{Resources: []*werbotv1.AccessibleResource{
		{Id: s.resource.ID.String(), Name: s.resource.Name, Type: s.resource.Type, Allowed: true}}}), nil
}

// toolBackend, toolRequests and toolCalls are what the tools server calls;
// a method they do not have panics.
type (
	toolBackend struct {
		mcpserver.Backend
		api mcpserver.AgentAPI
	}
	toolRequests struct {
		mcpserver.RequestClient
		s *httpToolStand
	}
	toolCalls struct{ mcpserver.AgentClient }
)

func (b toolBackend) API() mcpserver.AgentAPI { return b.api }

func (r toolRequests) ListRequests(context.Context, *connect.Request[werbotv1.ListRequestsRequest]) (*connect.Response[werbotv1.ListRequestsResponse], error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	return connect.NewResponse(&werbotv1.ListRequestsResponse{Requests: slices.Clone(r.s.requests)}), nil
}

func (toolCalls) RecordToolCall(context.Context, *connect.Request[werbotv1.RecordToolCallRequest]) (*connect.Response[werbotv1.RecordToolCallResponse], error) {
	return connect.NewResponse(&werbotv1.RecordToolCallResponse{Id: uuid.NewString()}), nil
}

func (toolCalls) FinishToolCall(context.Context, *connect.Request[werbotv1.FinishToolCallRequest]) (*connect.Response[werbotv1.FinishToolCallResponse], error) {
	return connect.NewResponse(&werbotv1.FinishToolCallResponse{}), nil
}

// request calls http_request on the resource "cloud"; the call must not be a
// tool error.
func (m *mcpClient) request(t *testing.T, method, path, body string) mcpserver.HTTPOutput {
	t.Helper()
	res := m.call(t, "http_request", map[string]any{"resource": "cloud", "method": method, "path": path, "body": body})
	require.False(t, res.IsError, toolText(res))
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out mcpserver.HTTPOutput
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// budgetClock is the time of the request budget of a resource, an hour ahead of
// the gateway in this process: the budget takes the gateway's earlier time as
// this one, so nothing comes back until the test moves it.
type budgetClock struct {
	budget *httpproxy.Limiter
	now    time.Time
}

// stopBudget fills the budget of preset for resource, but for one request, and
// stops its clock.
func stopBudget(t *testing.T, resource uuid.UUID, preset string) *budgetClock {
	t.Helper()
	p, ok := presets.Lookup(preset)
	require.True(t, ok)
	c := &budgetClock{httpproxy.SharedLimiter(resource, httpproxy.Budget(p.Budget)), time.Now()}
	c.refill(t)
	return c
}

// refill moves the clock on by an hour and takes one request of the full budget.
func (c *budgetClock) refill(t *testing.T) {
	t.Helper()
	c.now = c.now.Add(time.Hour)
	ok, _ := c.budget.Allow(c.now)
	require.True(t, ok)
}

// empty takes all that is left.
func (c *budgetClock) empty() {
	for ok := true; ok; {
		ok, _ = c.budget.Allow(c.now)
	}
}

// The tool and the site connector agree on every answer of the gateway: a read
// passes, a write waits for its approval and then goes out once, a request the
// policy cannot read is denied, one past the budget is told when to come back.
// The secret fields of a preset are masked.
func TestHTTPRequestToolSite(t *testing.T) {
	up := startFakeCloud(t)
	stand := func(preset string) *httpToolStand {
		config, err := protojson.Marshal(up.config(preset))
		require.NoError(t, err)
		return newHTTPToolStand(t, siteconnector.New(), gateway.Resource{ID: uuid.New(), Name: "cloud", Type: "site", Config: config},
			gateway.Secret{Kind: "api_key", Value: []byte(cloudToken)})
	}
	s := stand("digitalocean")
	out := s.request(t, http.MethodGet, "/v2/droplets", "")
	assert.Equal(t, "ok", out.Status)
	assert.Equal(t, http.StatusOK, out.HTTPStatus)
	assert.Contains(t, out.Body, "web-1")

	const volume = `{"name":"a"}`
	before := len(up.seen())
	out = s.request(t, http.MethodPost, "/v2/volumes", volume)
	assert.Equal(t, "pending_approval", out.Status, out.Message)
	require.Len(t, s.requests, 1)
	assert.Equal(t, s.requests[0].GetId(), out.ApprovalID)
	assert.Equal(t, s.requests[0].GetUrl(), out.ApprovalURL)
	out = s.request(t, http.MethodPost, "/v2/droplets/1/actions", "reboot")
	assert.Equal(t, "denied", out.Status)
	assert.Contains(t, out.Body, `"classes":["opaque"]`)
	assert.Len(t, up.seen(), before, "neither went out")

	s.approveAll()
	clock := stopBudget(t, s.resource.ID, "digitalocean")
	clock.empty()
	out = s.request(t, http.MethodPost, "/v2/volumes", volume)
	assert.Equal(t, "ok", out.Status)
	assert.Equal(t, http.StatusTooManyRequests, out.HTTPStatus)
	assert.Equal(t, "1", out.Headers["Retry-After"])
	assert.Equal(t, "werbot: request budget exceeded; send the request again after 1 seconds", out.Message)
	assert.Len(t, up.seen(), before, "a request past the budget never goes out")
	clock.refill(t)
	assert.Equal(t, http.StatusOK, s.request(t, http.MethodPost, "/v2/volumes", volume).HTTPStatus)
	got := up.seen()[before:]
	require.Len(t, got, 1)
	assert.Equal(t, "POST /v2/volumes", got[0].line)
	assert.Equal(t, volume, got[0].body)
	assert.Len(t, s.requests, 1, "the approval outlives the 429")

	out = stand("hetzner").request(t, http.MethodGet, "/v1/servers", "")
	assert.Equal(t, http.StatusOK, out.HTTPStatus)
	assert.Zero(t, strings.Count(out.Body, cloudapi.SecretMarker))
	assert.Equal(t, 3, strings.Count(out.Body, `"[masked]"`))
}

// A HEAD request that needs an approval names it like any other, although its
// answer has no body: it goes out once approved. One that the policy denies is
// denied, also while the same request still waits for an approval.
func TestHTTPRequestHeadE2E(t *testing.T) {
	s := startCloud(t)
	m := s.agent(t)
	head := func(path string) mcpserver.HTTPOutput { return m.request(t, http.MethodHead, path, "") }
	rule := func(effect string) {
		_, err := s.api.pol.CreateCommandRule(t.Context(), connect.NewRequest(&werbotv1.CreateCommandRuleRequest{
			Name: "reads-" + effect, Effect: effect, Classes: []string{"read"}, Subjects: &werbotv1.Subjects{AllAgents: true},
			ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{s.site.String()}}}))
		require.NoError(t, err)
	}
	turns := func(path, status string) (out mcpserver.HTTPOutput) {
		require.Eventually(t, func() bool { out = head(path); return out.Status == status }, 15*time.Second, 100*time.Millisecond)
		return out
	}
	require.Equal(t, http.StatusOK, head("/v2/droplets").HTTPStatus, "positive control")

	rule("approval")
	pending := turns("//v2/volumes?b=2&a=1", "pending_approval")
	assert.Equal(t, http.StatusForbidden, pending.HTTPStatus)
	assert.NotEmpty(t, pending.ApprovalURL)
	other := head("/v2/droplets")
	assert.Equal(t, "pending_approval", other.Status)
	assert.NotEqual(t, pending.ApprovalID, other.ApprovalID)
	s.approve(t, pending.ApprovalID)
	before := len(s.up.seen())
	assert.Equal(t, "ok", head("//v2/volumes?b=2&a=1").Status)
	got := s.up.seen()[before:]
	require.Len(t, got, 1)
	assert.Equal(t, "HEAD /v2/volumes?a=1&b=2", got[0].line)

	rule("deny")
	denied := turns("/v2/droplets", "denied")
	assert.Equal(t, http.StatusForbidden, denied.HTTPStatus)
	assert.Empty(t, denied.ApprovalID+denied.ApprovalURL)
	assert.Len(t, s.up.seen(), before+1)
}
