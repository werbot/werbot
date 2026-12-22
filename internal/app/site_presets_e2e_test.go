package app

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/e2e/cloudapi"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
)

// A person works with the cloud through werbot connect, whose token stands in
// for the cloud's: a rebuild waits for an approval. The agent reads, but gets
// no secrets and deletes nothing, and no approval is asked for it. The cloud
// gets the resource's token only.
func TestSiteL3DigitalOceanFlow(t *testing.T) {
	a, up := startApps(t), startFakeCloud(t)
	id := a.addSite(t, "cloud", up.config("digitalocean"))
	a.setCredential(t, id, "api_key", cloudToken)
	carol := a.approver(t, id)
	person := a.localPort(t, "cloud")
	const u, kubeconfig = "https://" + cloudHost, "/v2/kubernetes/clusters/k1/kubeconfig"

	res := do(t, person, http.MethodGet, u+"/v2/droplets", nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	assert.Contains(t, res.Body, "web-1")
	assert.Equal(t, http.StatusOK, do(t, person, http.MethodGet, u+kubeconfig, nil).StatusCode, "secrets of digitalocean need no approval")
	rebuild := siteRequest{method: http.MethodPost, target: "/v2/droplets/1/actions", contentType: "application/json", body: `{"type":"rebuild"}`}
	before := len(up.seen())
	answer := rebuild.send(t, person)
	a.decide(t, carol, true, "destructive", "POST /v2/droplets/1/actions body:type=rebuild\nbody sha256: ", answer, func() {
		assert.Len(t, up.seen(), before, "nothing goes out before the decision")
	})
	assert.Equal(t, http.StatusCreated, (<-answer).StatusCode)
	got := up.seen()[before:]
	require.Len(t, got, 1)
	assert.Equal(t, "POST /v2/droplets/1/actions", got[0].line)
	assert.Equal(t, rebuild.body, got[0].body)

	agent, _ := a.agent(t, cloudHost)
	assert.Equal(t, http.StatusOK, do(t, agent, http.MethodGet, u+"/v2/droplets", nil).StatusCode)
	before = len(up.seen())
	refusal(t, do(t, agent, http.MethodGet, u+kubeconfig, nil), "secrets")
	refusal(t, do(t, agent, http.MethodDelete, u+"/v2/droplets/1", nil), "destructive")
	assert.Len(t, up.seen(), before, "a refused request never goes out")
	assert.Equal(t, 1, a.count(t, `SELECT count(*) FROM approval`), "only the person's")

	for _, r := range up.seen() {
		assert.True(t, len(r.header["Authorization"]) == 1 && r.header.Get("Authorization") == "Bearer "+cloudToken, "%s: the resource's token only", r.line)
		assert.Zero(t, len(r.header.Values(httpsfront.TokenHeader)), r.line) // the count only: a value would be a secret
	}
}

// The agent gets a list of servers without its secret fields, a person gets it
// whole, and a password reset after an approval. The budget of the cloud holds
// for all sessions of the resource: a request past it never goes out, and an
// approval outlives the 429.
func TestSiteL3HetznerSecretsAndBudget(t *testing.T) {
	a, up := startApps(t), startFakeCloud(t)
	id := a.addSite(t, "cloud", up.config("hetzner"))
	a.setCredential(t, id, "api_key", cloudToken)
	carol := a.approver(t, id)
	const u = "https://" + cloudHost
	b := a.browser(t, 0, nil)
	require.Equal(t, http.StatusOK, a.login(t, b, cloudHost).StatusCode)
	person := a.lastSession(t, httpsfront.Name, id)
	agent, token := a.agent(t, cloudHost)
	run := a.lastSession(t, httpsfront.Name, id)
	require.NotEqual(t, person, run)

	assert.Equal(t, 3, strings.Count(do(t, b, http.MethodGet, u+"/v1/servers", nil).Body, cloudapi.SecretMarker), "a person gets the original")
	res := do(t, agent, http.MethodGet, u+"/v1/servers", nil)
	assert.True(t, strings.Contains(res.Body, "db-1")) // a failure message would show the body
	assert.Zero(t, strings.Count(res.Body, cloudapi.SecretMarker))
	assert.Equal(t, 3, strings.Count(res.Body, `"[masked]"`))
	reset := siteRequest{method: http.MethodPost, target: "/v1/servers/1/actions/reset_password"}
	answer := reset.send(t, b)
	a.decide(t, carol, true, "secrets", "POST "+reset.target, answer, func() {})
	res = <-answer
	assert.Equal(t, http.StatusCreated, res.StatusCode)
	assert.Equal(t, 1, strings.Count(res.Body, cloudapi.SecretMarker), "a person gets the new password")

	clock := stopBudget(t, id, "hetzner")
	before := len(up.seen())
	assert.Equal(t, 3599, a.drain(t, b, u+"/v1/servers/1", 3700), "3600 an hour, of which the clock took one")
	res = <-reset.send(t, b)
	require.Equal(t, http.StatusTooManyRequests, res.StatusCode)
	assert.Equal(t, "1", res.Header.Get("Retry-After"))
	assert.Equal(t, "gateway", res.Header.Get("Werbot-Answer"))
	assert.JSONEq(t, `{"error":"werbot: request budget exceeded"}`, res.Body)
	assert.Equal(t, http.StatusTooManyRequests, do(t, agent, http.MethodGet, u+"/v1/servers", nil).StatusCode, "the agent's session has the same budget")
	assert.Len(t, up.seen(), before+3599, "a request past the budget never goes out")
	clock.refill(t)
	assert.Equal(t, http.StatusCreated, (<-reset.send(t, b)).StatusCode)
	assert.Len(t, up.seen(), before+3600)
	assert.Equal(t, 1, a.count(t, `SELECT count(*) FROM approval`), "the approval outlives the 429")

	require.NoError(t, a.terminate(t, person, "done"))
	require.NoError(t, a.terminate(t, run, "done"))
	lineOf(t, a.querylog(t, a.web, person, cloudapi.SecretMarker, cloudToken), "GET /v1/servers")
	lineOf(t, a.querylog(t, a.web, run, cloudapi.SecretMarker, cloudToken, token), "GET /v1/servers")
	for _, table := range []string{"audit_event", "approval"} {
		assert.Zero(t, a.count(t, `SELECT count(*) FROM `+table+` r WHERE strpos(r::text, $1) > 0 OR strpos(r::text, $2) > 0`, cloudapi.SecretMarker, cloudToken), table)
	}
}

// An application that repeats its credential cookie in a body and a header shows
// it to a person, never to an agent; a renewed cookie is hidden from both.
func TestSiteAgentSeesNoCredential(t *testing.T) {
	const credential, renewed = "rt-k2-cookie-value", "rt-k2-cookie-renewed" //nolint:gosec // synthetic markers
	a, up := startApps(t), startFakeCloud(t)
	id := a.addSite(t, "cloud", up.config(""))
	a.setCredential(t, id, "cookie", "sid="+credential)
	up.setSay(reply{StatusCode: http.StatusOK, Body: `{"note":"your cookie is ` + credential + `","n":1}`, Header: http.Header{
		"Content-Type": {"application/json"}, "Werbot-Answer": {"gateway"}, "X-Debug": {"sid=" + credential}, "Set-Cookie": {"sid=" + renewed + "; Path=/", "lang=en; Path=/"}}})
	const u = "https://" + cloudHost + sayPath
	b := a.browser(t, 0, nil)
	require.Equal(t, http.StatusOK, a.login(t, b, cloudHost).StatusCode)
	all := func(r reply) string {
		var h strings.Builder
		require.NoError(t, r.Header.Write(&h))
		return h.String() + r.Body
	}
	own := do(t, b, http.MethodGet, u, nil)
	person := all(own)
	assert.Equal(t, 2, strings.Count(person, credential), "positive control: the application's answer")
	assert.Zero(t, strings.Count(person, renewed))
	assert.Equal(t, []string{"sid=[masked]; Path=/", "lang=en; Path=/"}, own.Header.Values("Set-Cookie"))
	assert.Empty(t, own.Header.Values("Werbot-Answer"), "the application cannot mark its answer as the gateway's")

	agent, _ := a.agent(t, cloudHost)
	res := do(t, agent, http.MethodGet, u, nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	assert.Zero(t, strings.Count(all(res), credential))
	assert.Zero(t, strings.Count(all(res), renewed))
	assert.True(t, strings.Contains(res.Body, `"n":1`)) // a failure message would show the answer
	assert.Empty(t, res.Header.Values("Werbot-Answer"))
	assert.True(t, slices.Contains(res.Header.Values("Set-Cookie"), "lang=en; Path=/"), "a cookie of the application itself")
	got := up.seen()
	assert.True(t, got[len(got)-1].header.Get("Cookie") == "sid="+credential, "the application gets its cookie")
}

// Behind header SSO the application sees the login and the role of the session
// only, whatever a person or an agent sends under these names in any spelling;
// an agent acts as its sponsor. A preset without a check of the header is
// unverified in the audit.
func TestSiteHeaderSSOE2E(t *testing.T) {
	const forged = "forged"
	a, up := startApps(t), startFakeCloud(t)
	ops, _ := a.opsTeam(t)
	for _, tc := range []struct {
		preset, credential string
		edit               func(*sitev1.Config)
		want               map[string]string // lower-case header to its only value, "" for no header
		unverified         int
	}{
		{preset: "gitea", want: map[string]string{"x-webauth-user": "alice"}, unverified: 1},
		{preset: "grafana-proxy", want: map[string]string{"x-webauth-user": "alice", "x-webauth-role": "Editor"}, edit: func(c *sitev1.Config) {
			c.HeaderSsoAllowlist, c.RoleRules = true, []*sitev1.RoleRule{{TeamId: ops, Role: "Editor"}}
		}},
		{preset: "opensearch-dashboards", want: map[string]string{"x-proxy-user": "alice", "x-proxy-roles": ""}, edit: func(c *sitev1.Config) {
			c.HeaderSsoAllowlist = true
		}},
		{preset: "pgadmin", credential: `{"X-Pgadmin-Webserver-Secret":"` + cloudToken + `"}`,
			want: map[string]string{"x-remote-user": "alice", "x-pgadmin-webserver-secret": cloudToken}},
	} {
		cfg, host := up.config(tc.preset), tc.preset+"."+e2eAppsDomain
		cfg.HeaderSsoAck = true
		if tc.edit != nil {
			tc.edit(cfg)
		}
		id := a.addSite(t, tc.preset, cfg)
		if tc.credential != "" {
			a.setCredential(t, id, "headers", tc.credential)
		}
		b := a.browser(t, 0, nil)
		require.Equal(t, http.StatusOK, a.login(t, b, host).StatusCode, tc.preset)
		assert.Equal(t, tc.unverified, a.count(t, `SELECT count(*) FROM audit_event WHERE action = 'app.open' AND target_id = $1
			AND data->'header_sso_unverified' = 'true'`, id.String()), tc.preset)
		agent, _ := a.agent(t, host)
		send := http.Header{}
		for name := range tc.want {
			send[http.CanonicalHeaderKey(name)], send[name], send[strings.ReplaceAll(name, "-", "_")] = []string{forged}, []string{forged}, []string{forged}
		}
		for who, c := range map[string]*http.Client{"person": b, "agent": agent} {
			before := len(up.seen())
			res := do(t, c, http.MethodGet, "https://"+host+"/any", send)
			require.Equal(t, http.StatusOK, res.StatusCode, "%s: %s", tc.preset, who)
			assert.False(t, who == "agent" && strings.Contains(res.Body, cloudToken), "the echo of the application shows the agent no secret")
			got := up.seen()[before:]
			require.Len(t, got, 1)
			for name, want := range tc.want {
				values := foldedValues(got[0].header, name)
				n := 1
				if want == "" {
					n = 0
				}
				assert.True(t, len(values) == n && strings.Join(values, "") == want, "%s: %s: %d values of %s", tc.preset, who, len(values), name)
			}
		}
	}
}

// A role that travels in a header is that of the session, so the open sessions
// of a person and of their agent end when the person leaves the team that gave
// it; the next request opens a new one and carries the role of now.
func TestSiteHeaderRoleChange(t *testing.T) {
	a, up := startApps(t), startFakeCloud(t)
	ops, leave := a.opsTeam(t)
	cfg := up.config("grafana-proxy")
	cfg.HeaderSsoAck, cfg.HeaderSsoAllowlist, cfg.RoleRules = true, true, []*sitev1.RoleRule{{TeamId: ops, Role: "Editor"}}
	id := a.addSite(t, "cloud", cfg)
	b := a.browser(t, 0, nil)
	require.Equal(t, http.StatusOK, a.login(t, b, cloudHost).StatusCode)
	agent, _ := a.agent(t, cloudHost)
	role := func(c *http.Client) string { // that the application sees; "" while an old session drains
		before := len(up.seen())
		if do(t, c, http.MethodGet, "https://"+cloudHost+"/any", nil).StatusCode != http.StatusOK {
			return ""
		}
		return up.seen()[before].header.Get("X-Webauth-Role")
	}
	assert.Equal(t, "Editor", role(b))
	assert.Equal(t, "Editor", role(agent))
	assert.Equal(t, 2, a.count(t, `SELECT count(*) FROM session WHERE resource_id = $1`, id))

	leave()
	require.Eventually(t, func() bool {
		return a.count(t, `SELECT count(*) FROM session WHERE resource_id = $1 AND end_reason = 'access_revoked'`, id) == 2
	}, settle, 50*time.Millisecond, "both sessions end")
	for who, c := range map[string]*http.Client{"person": b, "agent": agent} {
		got := ""
		require.Eventually(t, func() bool { got = role(c); return got != "" }, 10*time.Second, 50*time.Millisecond, who)
		assert.Equal(t, "Viewer", got, who)
	}
}

// foldedValues are the values of every header of h that an application could
// read as name (lower case): any case, "_" for "-".
func foldedValues(h http.Header, name string) []string {
	var out []string
	for k, vs := range h {
		if strings.ReplaceAll(strings.ToLower(k), "_", "-") == name {
			out = append(out, vs...)
		}
	}
	return out
}
