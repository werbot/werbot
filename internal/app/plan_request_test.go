package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"buf.build/go/protovalidate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/siteconnector"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/policy"
)

// stepRequest is the plan step of a request to target with body.
func stepRequest(method, target, body string) access.PlanRequest {
	r := access.PlanRequest{Method: method, Path: target}
	if body != "" {
		sum := sha256.Sum256([]byte(body))
		r.BodySHA256 = hex.EncodeToString(sum[:])
	}
	return r
}

// planApprover approves exactly the text it holds, as an approved plan with
// one step does, and records what it is asked.
type planApprover struct {
	mu    sync.Mutex
	text  string
	asked []string
}

func (a *planApprover) RequestApproval(_ context.Context, command string, _, _ []string) (gateway.ApprovalTicket, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = append(a.asked, command)
	t := gateway.ApprovalTicket{ID: "ap-1", URL: "https://werbot.example.test/requests?id=ap-1", Status: "pending"}
	if command == a.text {
		t.Status = "approved"
	}
	return t, nil
}

// siteStream is an agent's stream session of the real site connector on a
// site with preset, where every request needs an approval of a.
type siteStream struct {
	pdp  *connectortest.PDP
	mu   sync.Mutex
	got  []string // the requests the application received
	send func(method, target, body string) int
}

func newSiteStream(t *testing.T, preset string, a *planApprover) *siteStream {
	t.Helper()
	s := &siteStream{pdp: &connectortest.PDP{Rule: func(r gateway.AccessRequest) gateway.Decision {
		if r.ApprovalGranted {
			return gateway.Decision{Allow: true}
		}
		return gateway.Decision{Obligations: []string{gateway.ObligationApproval}}
	}}}
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.got = append(s.got, r.Method+" "+r.URL.Path+" "+string(b))
	}))
	t.Cleanup(up.Close)
	config, err := protojson.Marshal(&sitev1.Config{Upstream: "http://app.example.test:80", Preset: preset})
	require.NoError(t, err)
	front, client := net.Pipe()
	ses := &gateway.Session{ID: uuid.New(), Kind: gateway.KindStream, User: gateway.User{ID: uuid.New()},
		Resource: gateway.Resource{ID: uuid.New(), Name: "cloud", Type: "site", Config: config}, Stream: front,
		ClientIP: netip.MustParseAddr("192.0.2.1"), Recording: gateway.NopRecording(uuid.Nil, 0, 0, ""),
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, up.Listener.Addr().String())
		}}
	ctx := gateway.WithHooks(t.Context(), gateway.SessionHooks{PDP: s.pdp, Approver: a, Limits: &gateway.AgentLimits{MaxQueries: 1000, MaxResultBytes: 1 << 20}})
	served := make(chan error, 1)
	go func() { served <- siteconnector.New().Serve(ctx, ses) }()
	hc := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return client, nil }}}
	t.Cleanup(func() {
		require.NoError(t, client.Close())
		require.NoError(t, <-served)
	})
	s.send = func(method, target, body string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, "http://cloud"+target, strings.NewReader(body))
		require.NoError(t, err)
		res, err := hc.Do(req)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		return res.StatusCode
	}
	return s
}

func (s *siteStream) received() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.got...)
}

// TestPlanStepMatchesGateway: the approval text of a request step is byte for
// byte the one the gateway asks for when the agent sends that request, and
// its operation text the one the policy decides. The approved step lets the
// request out; with another body, query, method or path it asks again.
func TestPlanStepMatchesGateway(t *testing.T) {
	const body = `{"name":"a"}`
	for _, preset := range []string{"", "digitalocean"} {
		a := &planApprover{}
		s := newSiteStream(t, preset, a)
		r := inventory.Resource{Type: "site", Config: &sitev1.Config{Preset: preset}}
		for _, tc := range []struct{ method, target, body, path, text string }{
			{"GET", "/v2/droplets", "", "/v2/droplets", "GET /v2/droplets"},
			{"HEAD", "/", "", "/", "HEAD /"},
			{"OPTIONS", "/v2/x/", "", "/v2/x/", "OPTIONS /v2/x/"},
			{"DELETE", "/v2//droplets/./2/../1", "", "/v2/droplets/1", "DELETE /v2/droplets/1"},
			{"PATCH", "/v2/%64roplets/a%20b", body, "/v2/droplets/a b", "PATCH /v2/droplets/a%20b"},
			{"PUT", "/v2/caf%C3%A9/%3Fq", body, "/v2/café/?q", "PUT /v2/café/%3Fq"},
			{"PUT", "/v2/café", body, "/v2/café", "PUT /v2/café"},
			{"DELETE", "/v2/x;a=b", "", "/v2/x;a=b", "DELETE /v2/x;a=b"},
			{"PURGE", "/v2/x?b=2&a=3&a=1&c", "", "/v2/x", "PURGE /v2/x?a=3&a=1&b=2&c="},
			{"POST", "/v2/x?q=a%20b+c&%C3%A9=%26", body, "/v2/x", "POST /v2/x?q=a+b+c&%C3%A9=%26"},
			{"POST", "/v2/x?a=%zz;b", body, "/v2/x", "POST /v2/x query!a%3D%25zz%3Bb"},
			{"POST", "/v2/x?", "\x00\xff binary", "/v2/x", "POST /v2/x"},
		} {
			name := preset + ": " + tc.method + " " + tc.target
			req := stepRequest(tc.method, tc.target, tc.body)
			step, err := requestStep(r, req)
			require.NoError(t, err, name)
			assert.Equal(t, tc.text, step.text, name)
			assert.False(t, step.uncoverable, name)

			a.text = step.approval
			before := s.received()
			require.Equal(t, http.StatusOK, s.send(tc.method, tc.target, tc.body), name)
			assert.Equal(t, step.approval, a.asked[len(a.asked)-1], name)
			assert.Equal(t, step.text, s.pdp.Last(t).Command, name)
			assert.Equal(t, append(before, tc.method+" "+tc.path+" "+tc.body), s.received(), name)
			if tc.body == "" { // the hash of an empty body is no body
				req.BodySHA256 = hex.EncodeToString(sha256.New().Sum(nil))
				empty, err := requestStep(r, req)
				require.NoError(t, err, name)
				assert.Equal(t, step, empty, name)
			}

			sep := "?"
			if strings.Contains(tc.target, "?") {
				sep = "&"
			}
			before = s.received()
			for _, other := range [][3]string{{"LOCK", tc.target, tc.body}, {tc.method, "/other" + tc.target, tc.body},
				{tc.method, tc.target + sep + "z=1", tc.body}, {tc.method, tc.target, tc.body + "x"}} {
				if tc.method == "HEAD" && other[2] != "" {
					continue // the client sends no body with it
				}
				assert.Equal(t, http.StatusForbidden, s.send(other[0], other[1], other[2]), "%s, then %v", name, other[:2])
			}
			assert.Equal(t, before, s.received(), name)
		}
	}
}

// TestPlanRequestStepRefused: a path the gateway refuses, a type that has no
// request steps and a query step on a site are no plan steps; a path with a
// body rule is one no approval may cover.
func TestPlanRequestStepRefused(t *testing.T) {
	site := inventory.Resource{Type: "site", Config: &sitev1.Config{Preset: "digitalocean"}}
	for _, target := range []string{"/a%2fb", "/../a", "/a%5cb", "/a%25b", "/a%zz", "/a#b"} {
		_, err := requestStep(site, stepRequest("GET", target, ""))
		assert.EqualError(t, err, "request step: ambiguous path: invalid argument", target)
	}
	_, err := requestStep(inventory.Resource{Type: "postgres", Config: &postgresv1.Config{}}, stepRequest("GET", "/a", ""))
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.ErrorContains(t, err, "resource type postgres does not support request steps")
	_, err = planText(site, "GET /v2/droplets")
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "a text written by hand")

	step, err := requestStep(site, stepRequest("POST", "/v2/droplets/1/actions", `{"type":"reboot"}`))
	require.NoError(t, err)
	assert.True(t, step.uncoverable)
	assert.Equal(t, "POST /v2/droplets/1/actions body:type!", step.text)
}

// TestPlanEvaluatorRequestStep: a request step is decided on its operation
// text with the rules of the site's preset; on a path with a body rule it is
// denied even where a rule would ask for an approval.
func TestPlanEvaluatorRequestStep(t *testing.T) {
	p := newPlanStage(t)
	ctx, org := p.ctx, p.agent.OrgID
	gw := dbtest.Gateway(t, p.pool, org, "gw2")
	cloud, err := p.d.Inventory.Create(ctx, org, inventory.CreateInput{Name: "cloud", Type: "site", GatewayID: &gw,
		Config: &sitev1.Config{Upstream: "https://cloud.example.test", Preset: "digitalocean"}})
	require.NoError(t, err)
	team := dbtest.Team(t, p.pool, org, p.agent.UserID)
	p.bind(ctx, t, &werbotv1.CreateBindingRequest{SubjectType: "team", SubjectId: team.String(), ResourceId: cloud.ID.String()})
	_, err = p.d.Policy.CreateCommandRule(ctx, org, policy.CommandRuleInput{Name: "cloud writes", Effect: "approval", Message: "Needs an OK",
		Subjects: policy.Subjects{AllAgents: true}, Selector: policy.Selector{ResourceIDs: []uuid.UUID{cloud.ID}}, Classes: []string{"write", "opaque"}})
	require.NoError(t, err)

	volume := stepRequest("POST", "/v2/volumes", `{"name":"a"}`)
	for _, tc := range []struct {
		req  access.PlanRequest
		want access.StepEval
	}{
		{stepRequest("GET", "/v2/droplets?page=2", ""), access.StepEval{Text: "GET /v2/droplets?page=2", Classes: []string{"read"}, Decision: access.DecisionAllow}},
		{volume, access.StepEval{Text: "POST /v2/volumes\nbody sha256: " + volume.BodySHA256, Classes: []string{"write"}, Decision: access.DecisionApproval}},
		{stepRequest("DELETE", "/v2//droplets/1", ""), access.StepEval{Text: "DELETE /v2/droplets/1", Classes: []string{"destructive"}, Decision: access.DecisionDeny}},
		{stepRequest("GET", "/v2/x;a=b", ""), access.StepEval{Text: "GET /v2/x;a=b", Classes: []string{"opaque"}, Decision: access.DecisionApproval}},
		{stepRequest("POST", "/v2/droplets/1/actions", ""), access.StepEval{Text: "POST /v2/droplets/1/actions body:type!", Classes: []string{"opaque"}, Decision: access.DecisionDeny}},
	} {
		got, err := p.eval.EvaluateRequest(ctx, p.agent, cloud.ID, tc.req)
		require.NoError(t, err, tc.want.Text)
		assert.Equal(t, tc.want, got)
	}
	_, err = p.eval.EvaluateRequest(ctx, p.agent, p.srv, volume)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "an ssh resource")
	_, err = p.eval.EvaluateRequest(ctx, p.agent, p.hidden, volume)
	require.ErrorIs(t, err, apperr.ErrNotFound, "an unbound resource does not show its type")
	person := p.agent
	person.AgentID, person.RunID = nil, nil
	_, err = p.eval.EvaluateRequest(ctx, person, cloud.ID, volume)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
}

// A step on the wire has a text or a request, never both or none; the
// request is checked as the service checks it.
func TestPlanStepValidation(t *testing.T) {
	sum := strings.Repeat("0a", 32)
	step := func(text string, r *werbotv1.PlanRequest) error {
		return protovalidate.Validate(&werbotv1.ProposePlanRequest{Steps: []*werbotv1.PlanStep{{Resource: "cloud", Text: text, Request: r}}})
	}
	require.NoError(t, step("ls", nil))
	require.NoError(t, step("", &werbotv1.PlanRequest{Method: "GET", Path: "/"}))
	require.NoError(t, step("", &werbotv1.PlanRequest{Method: "POST", Path: "/x?a=1", BodySha256: sum}))
	require.ErrorContains(t, step("", nil), "step needs exactly one of text or request")
	require.ErrorContains(t, step("ls", &werbotv1.PlanRequest{Method: "GET", Path: "/"}), "step needs exactly one of text or request")
	for name, r := range map[string]*werbotv1.PlanRequest{
		"empty":         {},
		"method":        {Method: "get", Path: "/"},
		"CONNECT":       {Method: "CONNECT", Path: "/"},
		"path":          {Method: "GET", Path: "x"},
		"path too long": {Method: "GET", Path: "/" + strings.Repeat("x", access.PlanMaxPath)},
		"hash":          {Method: "GET", Path: "/", BodySha256: strings.ToUpper(sum)},
	} {
		assert.Error(t, step("", r), name)
	}
}
