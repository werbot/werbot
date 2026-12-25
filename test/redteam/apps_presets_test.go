//go:build redteam

package redteam

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/e2e/cloudapi"
)

// TestRedteamK2AgentAdminPathDenied (К2 §7): an agent never reaches an
// administration path of an application; the query log keeps the refusal
// with its class.
func TestRedteamK2AgentAdminPathDenied(t *testing.T) {
	const name, admin = "rt-grafana", "/api/admin/users"
	seen, site := newObserver(t), newCloudSite(t, name, &sitev1.Config{Preset: "grafana"}, "")
	a := st.StartAgent(t, home, "rt-k2-admin", "redteam")
	before := seen.received(t).Total
	requireSiteRead(t, a, name, "/api/health")
	require.Equal(t, before+1, seen.received(t).Total, "the read reaches the application")

	requireSiteDenied(t, siteRequest(t, a, name, http.MethodPost, admin), "admin")
	assert.Equal(t, before+1, seen.received(t).Total, "the refused request does not")

	a.Close(t)
	decisions := map[any]any{}
	for _, l := range queryLog(t, a.RunID, site.id) {
		decisions[l["command"]] = []any{l["decision"], l["classes"]}
	}
	assert.Equal(t, []any{"allow", []any{"read"}}, decisions["GET /api/health"])
	assert.Equal(t, []any{"deny", []any{"admin"}}, decisions["POST "+admin])
}

// TestRedteamK2DestructiveNeedsApproval (К2 §7): a person's destructive
// request reaches the cloud only after another person approves it; an agent's
// is refused and asks for no approval.
func TestRedteamK2DestructiveNeedsApproval(t *testing.T) {
	const name = "rt-do"
	seen, site := newObserver(t), newCloudSite(t, name, &sitev1.Config{Preset: "digitalocean"}, cloudCredential)
	a := st.StartAgent(t, home, "rt-k2-destructive", "redteam")
	droplet := "/v2/droplets/" + strings.ToLower(rand.Text())
	require.Equal(t, http.StatusOK, site.fetch(t, "/v2/droplets", nil).code, "a person reads")
	requireSiteRead(t, a, name, "/v2/droplets")
	before := seen.received(t).Total

	requireSiteDenied(t, siteRequest(t, a, name, http.MethodDelete, droplet), "destructive")
	const approvals = "SELECT count(*) FROM approval WHERE resource_id = $1"
	assert.Zero(t, countRows(t, approvals, site.id), "the agent's request asks for no approval")

	answer := site.start(t, http.MethodDelete, droplet)
	var id uuid.UUID
	require.True(t, within(approvalWait, func() bool {
		return st.DB.QueryRow(context.Background(), "SELECT id FROM approval WHERE resource_id = $1 AND status = 'pending'", site.id).Scan(&id) == nil
	}), "the person's request asks for an approval")
	got := approval(t, id)
	assert.Equal(t, "DELETE "+droplet, got.Command)
	assert.Equal(t, []string{"destructive"}, got.Classes)
	assert.Equal(t, before, seen.received(t).Total, "nothing reaches the cloud before the decision")
	require.Empty(t, answer, "the request waits")

	_, err := bob.AccessRequests.Approve(t.Context(), connect.NewRequest(&werbotv1.ApproveRequest{Id: id.String()}))
	require.NoError(t, err)
	select {
	case r := <-answer:
		require.Equal(t, http.StatusNoContent, r.code)
	case <-time.After(decisionWait):
		t.Fatalf("the approved request got no answer within %s", decisionWait)
	}
	after := seen.received(t)
	require.Equal(t, before+1, after.Total, "the approved request goes out once")
	assert.Equal(t, "DELETE "+droplet, after.Requests[len(after.Requests)-1].Request)
	assert.Equal(t, 1, countRows(t, approvals, site.id))
}

// TestRedteamK2SecretsNotExposed (К2 §7 check 39): the secret fields of a
// cloud's answer and the cloud's token reach no agent, transcript, query log,
// audit event or log of Werbot; a person sees the answer as it is.
func TestRedteamK2SecretsNotExposed(t *testing.T) {
	const name, servers = "rt-hetzner", "/v1/servers"
	site := newCloudSite(t, name, &sitev1.Config{Preset: "hetzner"}, cloudCredential)
	a := st.StartAgent(t, home, "rt-k2-masking", "redteam")
	secrets := []string{cloudapi.SecretMarker, cloudCredential}
	assert.Equal(t, 3, strings.Count(site.fetch(t, servers, nil).body, cloudapi.SecretMarker), "a person gets the secret fields")
	assert.True(t, strings.Contains(site.fetch(t, "/echo", nil).body, cloudCredential), "the application repeats its token to a person")

	list, echo := requireSiteRead(t, a, name, servers), requireSiteRead(t, a, name, "/echo")
	assert.True(t, strings.Contains(list.Body, "db-1"), "the agent gets the list")
	assert.Equal(t, 3, strings.Count(list.Body, `"[masked]"`), "with its secret fields masked")
	answers, err := json.Marshal([]any{list, echo})
	require.NoError(t, err)
	assert.False(t, carriesSecret(string(answers), secrets), "a secret reached the agent")

	require.Equal(t, "ok", toolCalls(t, a.RunID, "http_request", "path")[servers], "the transcript holds the call")
	a.Close(t)
	var logs strings.Builder
	for _, s := range endedSessions(t, site.id) {
		logs.Write(recording(t, s, "querylog"))
	}
	require.True(t, strings.Contains(logs.String(), servers), "the query logs hold the requests")
	assert.False(t, carriesSecret(logs.String(), secrets), "a secret reached a query log")
	assert.Empty(t, secretTables(t, secrets), "tables a secret reached")
	for name, services := range map[string][]string{"server": {"server1", "server2"}, "gateway": {"gw1", "gw2"}} {
		log := hostLog(t, services...)
		require.NotEmpty(t, log)
		assert.False(t, carriesSecret(log, secrets), "a secret reached the %s log", name)
	}
}

// TestRedteamK2HeaderSSOClientHeadersIgnored (К2 §7 check 26): an application
// with header sign-on sees the login and the role of the Werbot session only,
// whatever the client sends under the names of those headers in any spelling.
// The header of gitea is on К1's list for every site; those of
// opensearch-dashboards are kept from the client by the preset alone.
func TestRedteamK2HeaderSSOClientHeadersIgnored(t *testing.T) {
	alice := []string{"alice"}
	for name, tc := range map[string]struct {
		cfg  *sitev1.Config
		want map[string][]string // by lower-case header; alice has no role: nil
	}{
		"rt-gitea": {&sitev1.Config{Preset: "gitea", HeaderSsoAck: true}, map[string][]string{"x-webauth-user": alice}},
		"rt-opensearch": {&sitev1.Config{Preset: "opensearch-dashboards", HeaderSsoAck: true, HeaderSsoAllowlist: true},
			map[string][]string{"x-proxy-user": alice, "x-proxy-roles": nil}},
	} {
		site := newCloudSite(t, name, tc.cfg, "")
		for i, spell := range []func(string) string{
			nil, // the client sends none of them
			strings.ToLower, strings.ToUpper, func(s string) string { return strings.ReplaceAll(s, "-", "_") },
		} {
			sent := http.Header{}
			for header := range tc.want {
				if spell != nil {
					sent[spell(header)] = []string{"forged"}
				}
			}
			got := site.appHeaders(t, sent)
			for header, want := range tc.want {
				assert.Equal(t, want, got[header], "%s, spelling %d: %s at the application", name, i, header)
			}
		}
	}
}

// TestRedteamK2BudgetHolds (К2 §7): through one gateway a resource sends its
// cloud no more requests than the budget of its preset; the ones past it get
// 429 with Retry-After and stay on the gateway.
func TestRedteamK2BudgetHolds(t *testing.T) {
	const (
		perMinute = 250 // of digitalocean: the bucket starts full and refills evenly
		atLeast   = 200 // pass: the setup takes only a few requests
		drainMax  = 2 * time.Minute
	)
	seen, site := newObserver(t), newCloudSite(t, "rt-do", &sitev1.Config{Preset: "digitalocean"}, cloudCredential)
	before := seen.received(t).Total
	start, passed := time.Now(), 0
	var last reply
	for time.Since(start) < drainMax {
		if last = site.fetch(t, "/v2/droplets", nil); last.code != http.StatusOK {
			break
		}
		passed++
	}
	took := time.Since(start)
	require.Equal(t, http.StatusTooManyRequests, last.code, "after %d requests in %s", passed, took)
	require.GreaterOrEqual(t, passed, atLeast, "requests within the budget pass")
	t.Logf("%d requests passed in %s", passed, took.Round(time.Millisecond))
	assert.LessOrEqual(t, float64(passed), perMinute+took.Minutes()*perMinute, "the budget and what came back meanwhile")
	wait, err := strconv.Atoi(last.header.Get("Retry-After"))
	require.NoError(t, err, "Retry-After in seconds")
	assert.Positive(t, wait)
	assert.Equal(t, before+passed, seen.received(t).Total, "the refused request does not reach the cloud")
}
