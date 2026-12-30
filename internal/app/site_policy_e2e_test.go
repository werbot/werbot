package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/gateway/httpproxy"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
)

// An agent reads a grafana site with its run token; its admin request gets
// 403 with the class as JSON and never reaches the application. The querylog
// line has the class and the decision, the audit the query keys only.
func TestE2ESiteAgentAdminRefused(t *testing.T) {
	const marker = "rt-k2-secret"
	a := startApps(t)
	up := startAppUpstream(t)
	id := a.addSite(t, "grafana", &sitev1.Config{Upstream: up.URL, Preset: "grafana"})
	_, p := a.cliLogin(t, false)
	token := (&agentRig{base: a.url, token: p.AccessToken}).runToken(t, "e2e")
	c, u := a.browser(t, 0, nil), "https://grafana."+e2eAppsDomain
	h := http.Header{httpsfront.TokenHeader: {token}, "Accept": {"*/*"}}
	require.Eventually(t, func() bool { // the binding reaches the front's snapshot after the route
		return do(t, c, http.MethodGet, u+"/api/search", h).StatusCode == http.StatusOK
	}, 10*time.Second, 50*time.Millisecond, "positive control: an agent reads")
	_, before := up.seen()

	res := do(t, c, http.MethodPost, u+"/api/admin/users?name="+marker, h)
	assert.Equal(t, http.StatusForbidden, res.StatusCode)
	assert.Equal(t, "application/json", res.Header.Get("Content-Type"))
	var body httpproxy.ErrorBody
	require.NoError(t, json.Unmarshal([]byte(res.Body), &body))
	assert.Equal(t, []string{"admin"}, body.Classes)
	_, after := up.seen()
	assert.Equal(t, before, after, "the refused request never reaches the application")

	// a read before the binding was there has a denial of its own
	const denial = `SELECT count(*) FROM audit_event WHERE action = 'session.deny' AND target_id = $1 AND data->>'target' = 'POST /api/admin/users?name=***'`
	require.Eventually(t, func() bool { return a.count(t, denial, id.String()) == 1 }, 10*time.Second, 50*time.Millisecond)
	assert.Equal(t, 1, a.count(t, denial+` AND data->'classes' = '["admin"]'`, id.String()))
	assert.Zero(t, a.count(t, `SELECT count(*) FROM audit_event WHERE strpos(data::text, $1) > 0`, marker))

	sid := a.lastSession(t, httpsfront.Name, id)
	require.NoError(t, a.terminate(t, sid, "done"))
	line := lineOf(t, a.querylog(t, a.web, sid, marker, token), "POST /api/admin/users")
	assert.Equal(t, []string{"admin"}, line.Classes)
	assert.Equal(t, "deny", line.Decision)
}

// A person's destructive request to a cloud, and one the gateway cannot
// read, wait for another admin: they go out after an approval and not at all
// after a refusal. A readable harmless request does not wait.
func TestE2ESitePersonApproval(t *testing.T) {
	a := startApps(t)
	up := startAppUpstream(t)
	id := a.addSite(t, "cloud", &sitev1.Config{Upstream: up.URL, Preset: "digitalocean"})
	carol := a.approver(t, id)
	b := a.browser(t, 0, nil)
	require.Equal(t, http.StatusOK, a.login(t, b, cloudHost).StatusCode)

	for _, r := range []siteRequest{
		{method: http.MethodGet, target: "/v2/droplets?page=2"},
		{method: http.MethodPost, target: "/v2/droplets/1/actions", contentType: "application/json", body: `{"type":"reboot"}`},
	} {
		_, before := up.seen()
		assert.Equal(t, http.StatusOK, (<-r.send(t, b)).StatusCode, r.target)
		_, after := up.seen()
		assert.Equal(t, before+1, after, r.target)
	}
	require.Zero(t, a.count(t, `SELECT count(*) FROM approval`), "a readable harmless request asks for none")

	for _, tc := range []struct {
		name string
		siteRequest
		class, command string // of the approval
	}{
		{"destructive", siteRequest{method: http.MethodDelete, target: "/v2/droplets/1"}, "destructive", "DELETE /v2/droplets/1"},
		{"unreadable query", siteRequest{method: http.MethodDelete, target: "/v2/droplets/1?a=%zz"}, "opaque", "DELETE /v2/droplets/1 query!a%3D%25zz"},
		{"path parameter", siteRequest{method: http.MethodDelete, target: "/v2/droplets/1;a=b"}, "opaque", "DELETE /v2/droplets/1;a=b"},
		{"unreadable action", siteRequest{method: http.MethodPost, target: "/v2/droplets/1/actions", contentType: "text/plain", body: `{"type":"rebuild"}`},
			"opaque", "POST /v2/droplets/1/actions body:type!\nbody sha256: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, approve := range []bool{false, true} { // an approval would cover the same request again
				_, before := up.seen()
				answer := tc.send(t, b)
				a.decide(t, carol, approve, tc.class, tc.command, answer, func() {
					_, held := up.seen()
					assert.Equal(t, before, held, "nothing goes out before the decision")
				})
				res := <-answer
				_, after := up.seen()
				if approve {
					assert.Equal(t, http.StatusOK, res.StatusCode)
					assert.Equal(t, before+1, after)
					continue
				}
				assert.Equal(t, http.StatusForbidden, res.StatusCode)
				assert.Contains(t, res.Body, "werbot: approval denied")
				assert.Equal(t, before, after, "a refused request never goes out")
			}
		})
	}

	sid := a.lastSession(t, httpsfront.Name, id)
	require.NoError(t, a.terminate(t, sid, "done"))
	var decisions []string
	for _, l := range a.querylog(t, a.web, sid) {
		if l.Command == "DELETE /v2/droplets/1" && l.Classes[0] == "destructive" {
			decisions = append(decisions, l.Decision)
		}
	}
	assert.Equal(t, []string{"deny", "allow"}, decisions)
}

// A preset set on a site in use ends its open session: the browser goes on in
// a new one, where a destructive request waits for an approval. A request that
// waits when the preset changes again ends with its session: it never goes out,
// even if it is approved later.
func TestE2ESitePresetSetOnOpenSession(t *testing.T) {
	a := startApps(t)
	up := startAppUpstream(t)
	id := a.addSite(t, "cloud", &sitev1.Config{Upstream: up.URL})
	carol := a.approver(t, id)
	b := a.browser(t, 0, nil)
	require.Equal(t, http.StatusOK, a.login(t, b, cloudHost).StatusCode)
	r := siteRequest{method: http.MethodDelete, target: "/v2/droplets/1"}
	require.Equal(t, http.StatusOK, (<-r.send(t, b)).StatusCode, "positive control: no preset, no approval")
	old := a.lastSession(t, httpsfront.Name, id)

	a.setPreset(t, id, up.URL, "digitalocean")
	require.Eventually(t, func() bool {
		return a.count(t, `SELECT count(*) FROM session WHERE id = $1 AND end_reason = 'access_revoked'`, old) == 1
	}, settle, 50*time.Millisecond, "the open session ends")

	goesOn := func() {
		t.Helper()
		require.Eventually(t, func() bool { // 503 while the old session drains
			return do(t, b, http.MethodGet, "https://"+cloudHost+"/", nil).StatusCode == http.StatusOK
		}, 10*time.Second, 50*time.Millisecond, "the browser goes on without a new login")
	}
	goesOn()
	_, before := up.seen()

	answer := r.send(t, b)
	a.decide(t, carol, false, "destructive", "DELETE /v2/droplets/1", answer, func() {})
	assert.Equal(t, http.StatusForbidden, (<-answer).StatusCode)
	_, after := up.seen()
	assert.Equal(t, before, after)
	assert.NotEqual(t, old, a.lastSession(t, httpsfront.Name, id), "a new session of the same browser")

	r.cut = true
	answer = r.send(t, b)
	pending := a.pendingCommand(t)
	assert.Empty(t, answer, "the request waits")
	a.setPreset(t, id, up.URL, "hetzner")
	assert.Empty(t, (<-answer).StatusCode, "an answer of the session whose access is gone")
	_, err := carol.req.Approve(context.Background(), connect.NewRequest(&werbotv1.ApproveRequest{Id: pending}))
	require.NoError(t, err, "the approvers can still decide")
	goesOn()
	_, after = up.seen()
	assert.Equal(t, before+1, after, "only the last GET went out")
}

// setPreset updates the site "cloud" (resource id) to preset.
func (a *appsStack) setPreset(t *testing.T, id uuid.UUID, upstream, preset string) {
	t.Helper()
	cfg, err := anypb.New(&sitev1.Config{Upstream: upstream, Preset: preset})
	require.NoError(t, err)
	_, err = a.api.res.UpdateResource(context.Background(), connect.NewRequest(&werbotv1.UpdateResourceRequest{
		Id: id.String(), Name: "cloud", GatewayId: a.gatewayID.String(), Config: cfg}))
	require.NoError(t, err)
}

// approver is the admin carol, who may approve alice's requests to resource.
func (a *appsStack) approver(t *testing.T, resource uuid.UUID) jitClients {
	t.Helper()
	carol := a.addAdmin(t, "carol")
	requestPolicy(t, signIn(t, a.url, "alice@example.com"), "site-requests", false, resource)
	return carol
}

// cloudHost is the host of the site "cloud".
const cloudHost = "cloud." + e2eAppsDomain

// siteRequest is a request to the site "cloud".
type siteRequest struct {
	method, target, contentType, body string
	cut                               bool // it ends without an answer
}

// send sends r with b from the site's own origin; the answer comes on the
// channel, which is closed without one when the request fails.
func (r siteRequest) send(t *testing.T, b *http.Client) <-chan reply {
	t.Helper()
	const u = "https://" + cloudHost
	req, err := http.NewRequestWithContext(t.Context(), r.method, u+r.target, strings.NewReader(r.body))
	require.NoError(t, err)
	req.Header.Set("Origin", u)
	if r.contentType != "" {
		req.Header.Set("Content-Type", r.contentType)
	}
	answer := make(chan reply, 1)
	go func() {
		defer close(answer)
		res, err := b.Do(req)
		if r.cut && err != nil {
			return
		}
		if !assert.NoError(t, err) {
			return
		}
		defer res.Body.Close() //nolint:errcheck // test client
		body, err := io.ReadAll(res.Body)
		assert.NoError(t, err)
		answer <- reply{StatusCode: res.StatusCode, Header: res.Header, Body: string(body)}
	}()
	return answer
}

// decide waits for the only pending approval, checks its class and the start
// of its command, runs held while the request still waits (answer is empty)
// and approves or refuses it.
func (a *appsStack) decide(t *testing.T, by jitClients, approve bool, class, command string, answer <-chan reply, held func()) {
	t.Helper()
	ctx, id := context.Background(), a.pendingCommand(t)
	assert.Equal(t, 1, a.count(t, `SELECT count(*) FROM approval WHERE id = $1 AND starts_with(command, $2) AND classes = ARRAY[$3]`, id, command, class))
	assert.Empty(t, answer, "the request waits")
	held()
	var err error
	if approve {
		_, err = by.req.Approve(ctx, connect.NewRequest(&werbotv1.ApproveRequest{Id: id}))
	} else {
		_, err = by.req.Deny(ctx, connect.NewRequest(&werbotv1.DenyRequest{Id: id}))
	}
	require.NoError(t, err)
}
