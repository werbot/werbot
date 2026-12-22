package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/e2e/cloudapi"
	"github.com/werbot/werbot/internal/gateway/httpproxy"
	"github.com/werbot/werbot/internal/mcpserver"
)

// cloudStack is a stack with the site "cloud" (preset digitalocean) in front
// of a fake cloud, where a write of an agent needs an approval of dave.
type cloudStack struct {
	*stack
	up      *fakeCloud
	site    uuid.UUID
	dave    jitClients
	profile *clientauth.Profile
}

func startCloud(t *testing.T) *cloudStack {
	t.Helper()
	s := &cloudStack{stack: startStack(t), up: startFakeCloud(t)}
	s.setSSHAddress(t)
	s.site = s.createResource(t, s.gatewayID, "cloud", "site", s.up.config("digitalocean"), "", false)
	s.setCredential(t, s.site, "api_key", cloudToken)
	s.agentCommandRule(t, s.site, "approval", "write")
	s.dave = s.addAdmin(t, "dave")
	requestPolicy(t, signIn(t, s.url, "alice@example.com"), "cloud-writes", false, s.site)
	s.open(t, "cloud", s.site)
	_, s.profile = s.cliLogin(t, false)
	return s
}

// open binds alice to site name and waits until the gateway knows it, with
// every rule made before.
func (s *cloudStack) open(t *testing.T, name string, site uuid.UUID) {
	t.Helper()
	_, err := s.api.acc.CreateBinding(context.Background(), connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "user", SubjectId: s.alice, ResourceId: site.String()}))
	require.NoError(t, err)
	s.resourceReady(t, name)
}

// agent is a new run of alice's agent "e2e" over werbot mcp.
func (s *cloudStack) agent(t *testing.T) *mcpClient {
	t.Helper()
	return s.startMCP(t, mcpserver.Options{Profile: s.profile, Agent: "e2e"})
}

func (s *cloudStack) approve(t *testing.T, id string) {
	t.Helper()
	_, err := s.dave.req.Approve(context.Background(), connect.NewRequest(&werbotv1.ApproveRequest{Id: id}))
	require.NoError(t, err)
}

// requireOut checks that the cloud got the POST of body, and nothing else,
// since the first n requests.
func (s *cloudStack) requireOut(t *testing.T, n int, path, body string) {
	t.Helper()
	got := s.up.seen()[n:]
	require.Len(t, got, 1, "the request goes out exactly once")
	assert.Equal(t, "POST "+path, got[0].line)
	assert.Equal(t, body, got[0].body)
	assert.True(t, got[0].header.Get("Authorization") == "Bearer "+cloudToken, "with the credential of the resource")
}

// A plan approved by dave covers the request it names, method, path and body:
// it goes out once and asks for nothing. The same path with another body asks
// for an approval of its own. It is the same over stdio and /mcp.
func TestHTTPRequestPlanE2E(t *testing.T) {
	s := startCloud(t)
	r := s.startRemoteReplica(t)
	for name, m := range map[string]*mcpClient{"stdio": s.agent(t), "remote": r.connect(t).mcpClient} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, http.StatusOK, m.request(t, http.MethodGet, "/v2/droplets", "").HTTPStatus)
			body, before := `{"name":"`+name+`"}`, len(s.up.seen())
			sum := sha256.Sum256([]byte(body))
			hash := hex.EncodeToString(sum[:])
			plan := m.propose(t, map[string]any{"resource": "cloud", "request": map[string]any{"method": "POST", "path": "/v2/volumes?b=2&a=1", "body_sha256": hash}})
			require.Equal(t, "pending_approval", plan.Status)
			require.Len(t, plan.Steps, 1)
			assert.Equal(t, "approval", plan.Steps[0].Decision)
			assert.Equal(t, "POST /v2/volumes?a=1&b=2\nbody sha256: "+hash, plan.Steps[0].Text)
			s.approve(t, plan.ApprovalID)

			asked := s.commandApprovals(t)
			out := m.request(t, http.MethodPost, "/v2/volumes?b=2&a=1", body)
			assert.Equal(t, "ok", out.Status, out.Message)
			assert.Equal(t, http.StatusOK, out.HTTPStatus)
			s.requireOut(t, before, "/v2/volumes?a=1&b=2", body)
			assert.Equal(t, asked, s.commandApprovals(t), "a planned request asks for no approval")

			out = m.request(t, http.MethodPost, "/v2/volumes?b=2&a=1", body+" ")
			var refused httpproxy.ErrorBody
			require.NoError(t, json.Unmarshal([]byte(out.Body), &refused))
			assert.NotEmpty(t, refused.ApprovalID)
			assert.NotEqual(t, plan.ApprovalID, refused.ApprovalID)
			if name == "stdio" { // the replica of /mcp has a public URL of its own here, so the approval's link is not one of its own
				assert.Equal(t, "pending_approval", out.Status, out.Message)
				assert.Equal(t, refused.ApprovalID, out.ApprovalID)
			}
			assert.Equal(t, asked+1, s.commandApprovals(t))
			assert.Len(t, s.up.seen(), before+1)
		})
	}
}

// imitate makes the application answer a call with own, an answer the gateway
// gave the agent: the same status, text and mark. It is the application's
// answer then and says nothing for the gateway.
func (s *cloudStack) imitate(t *testing.T, m *mcpClient, own mcpserver.HTTPOutput) {
	t.Helper()
	require.NotEmpty(t, own.Message, "positive control: the gateway's own answer")
	s.up.setSay(reply{StatusCode: own.HTTPStatus, Body: own.Body, Header: http.Header{
		"Content-Type": {"application/json"}, "Werbot-Answer": {"gateway"}, "Retry-After": {own.Headers["Retry-After"]}}})
	before := len(s.up.seen())
	out := m.request(t, http.MethodGet, sayPath, "")
	require.Len(t, s.up.seen(), before+1)
	assert.Equal(t, mcpserver.HTTPOutput{Status: "ok", HTTPStatus: own.HTTPStatus, Body: own.Body, Headers: out.Headers}, out)
}

// A write goes out once, after its approval, however often the agent asks
// before; the budget of the cloud does not use the approval up. An application
// that copies an answer of the gateway deceives nobody.
func TestHTTPRequestApprovalE2E(t *testing.T) {
	s := startCloud(t)
	m := s.agent(t)
	const body = `{"name":"a"}`
	denied := m.request(t, http.MethodDelete, "/v2/droplets/1", "")
	assert.Equal(t, "denied", denied.Status, denied.Message)
	assert.Contains(t, denied.Body, `"classes":["destructive"]`)
	pending := m.request(t, http.MethodPost, "/v2/volumes", body)
	require.Equal(t, "pending_approval", pending.Status, pending.Message)
	assert.Equal(t, pending.ApprovalID, m.request(t, http.MethodPost, "/v2/volumes", body).ApprovalID, "the same request, the same approval")
	assert.Empty(t, s.up.seen())
	s.imitate(t, m, denied)
	s.imitate(t, m, pending)

	before := len(s.up.seen())
	s.approve(t, pending.ApprovalID)
	clock := stopBudget(t, s.site, "digitalocean")
	clock.empty()
	limited := m.request(t, http.MethodPost, "/v2/volumes", body)
	assert.Equal(t, http.StatusTooManyRequests, limited.HTTPStatus)
	assert.Len(t, s.up.seen(), before, "a request past the budget never goes out")
	clock.refill(t)
	assert.Equal(t, http.StatusOK, m.request(t, http.MethodPost, "/v2/volumes", body).HTTPStatus)
	s.requireOut(t, before, "/v2/volumes", body)
	assert.Equal(t, 1, s.commandApprovals(t), "the approval outlives the 429")
	s.imitate(t, m, limited)
}

// Five denied requests pause the run, which then sends nothing. Neither an
// allowed request over the same warm session nor a new session of the run
// resets the count (docs/agents.md).
func TestHTTPRequestDenialsPauseRun(t *testing.T) {
	s := startCloud(t)
	other := s.createResource(t, s.gatewayID, "other", "site", s.up.config(""), "", false)
	s.open(t, "other", other)
	m := s.agent(t)
	require.Equal(t, "ok", m.request(t, http.MethodGet, "/v2/droplets", "").Status)
	run := s.agentRun(t)
	inRow := func(status string, n int) {
		t.Helper()
		require.Eventually(t, func() bool {
			return s.count(t, `SELECT count(*) FROM agent_run WHERE id = $1 AND status = $2 AND denials_in_row = $3`, run, status, n) == 1
		}, 10*time.Second, 20*time.Millisecond, "%s after %d denials", status, n)
	}
	deny := func(n int) {
		t.Helper()
		for range n {
			require.Equal(t, "denied", m.request(t, http.MethodDelete, "/v2/droplets/1", "").Status)
		}
	}
	deny(2)
	inRow("running", 2)
	res := m.call(t, "http_request", map[string]any{"resource": "other", "method": "GET", "path": "/"})
	require.False(t, res.IsError, toolText(res))
	assert.Equal(t, 2, s.count(t, `SELECT count(*) FROM session WHERE agent_run_id = $1`, run), "the other site is a session of its own")
	inRow("running", 2)
	require.Equal(t, "ok", m.request(t, http.MethodGet, "/v2/droplets", "").Status)
	deny(2)
	inRow("running", 4)
	before := len(s.up.seen())
	deny(1)
	inRow("paused", 5)
	res = m.call(t, "http_request", map[string]any{"resource": "cloud", "method": "GET", "path": "/v2/droplets"})
	assert.True(t, res.IsError)
	assert.Contains(t, toolText(res), "agent run is not active")
	assert.Len(t, s.up.seen(), before)
	for _, r := range s.up.seen() {
		assert.True(t, strings.HasPrefix(r.line, "GET "), r.line)
	}
}

// Whatever the application repeats, the agent sees no secret field of the
// preset and no credential, and what the agent sends in a header or a body is
// not in its transcript, the approval or the audit.
func TestHTTPRequestSecretsE2E(t *testing.T) {
	const sent = "rt-k2-sent-by-agent"
	s := startCloud(t)
	s.up.setSay(reply{StatusCode: http.StatusOK, Body: `{"user":{"Password":"` + cloudapi.SecretMarker + `"},"note":"with ` + cloudToken + `","n":1}`,
		Header: http.Header{"Content-Type": {"application/json"}, "Etag": {`"` + cloudToken + `"`}, "Location": {"/next?t=" + cloudToken}}})
	m := s.agent(t)
	hidden := func(raw []byte) {
		t.Helper()
		for _, secret := range []string{cloudapi.SecretMarker, cloudToken, sent} {
			assert.Zero(t, strings.Count(string(raw), secret))
		}
	}
	args := map[string]any{"resource": "cloud", "method": "GET", "path": sayPath, "headers": map[string]any{"X-Note": sent}}
	res := m.call(t, "http_request", args)
	require.False(t, res.IsError, toolText(res))
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	hidden(raw)
	assert.True(t, strings.Contains(toolText(res), "[masked]") && strings.Contains(toolText(res), "/next?t="))
	got := s.up.seen()
	require.Len(t, got, 1)
	assert.True(t, got[0].header.Get("X-Note") == sent && got[0].header.Get("Authorization") == "Bearer "+cloudToken, "positive control: the application gets both")

	args["method"], args["body"] = "POST", `{"password":"`+sent+`"}`
	res = m.call(t, "http_request", args)
	require.False(t, res.IsError, toolText(res))
	run := s.agentRun(t)
	assert.Equal(t, 2, s.count(t, `SELECT count(*) FROM agent_tool_call WHERE run_id = $1 AND tool = 'http_request'`, run))
	assert.Equal(t, 1, s.commandApprovals(t))
	for _, table := range []string{"agent_tool_call", "approval", "audit_event"} {
		var rows []byte
		require.NoError(t, s.pool.QueryRow(t.Context(), `SELECT coalesce(json_agg(r), '[]')::text FROM `+table+` r`).Scan(&rows))
		require.Greater(t, len(rows), 2, table)
		hidden(rows)
	}
}
