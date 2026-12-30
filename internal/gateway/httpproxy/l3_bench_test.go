package httpproxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	_ "github.com/werbot/werbot/internal/connector/elasticsearch" // the built-in policies name every type
	_ "github.com/werbot/werbot/internal/connector/mongodb"
	_ "github.com/werbot/werbot/internal/connector/mysql"
	_ "github.com/werbot/werbot/internal/connector/postgres"
	_ "github.com/werbot/werbot/internal/connector/redis"
	"github.com/werbot/werbot/internal/connector/site/presets"
	"github.com/werbot/werbot/internal/connector/site/sitequery"
	_ "github.com/werbot/werbot/internal/connector/tcp"
	_ "github.com/werbot/werbot/internal/connector/telnet"
	_ "github.com/werbot/werbot/internal/connector/udp"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
	serverpolicy "github.com/werbot/werbot/internal/policy" //nolint:depguard // the server compiles the policies a gateway decides by; a copy would age
)

// budgetL3 is what the check of one request may add to the p50 of the proxy. The
// time depends on the processor: in December 2026 about 24 µs on a developer's Mac
// and 61 to 114 µs on the Linux test servers. The limit leaves room above that.
const budgetL3 = 150 * time.Microsecond

// agentPDP decides on a compiled snapshot for one agent's session, as the
// pipeline's session PDP does.
type agentPDP struct {
	*gateway.Policy
	base gateway.AccessRequest
}

func (p agentPDP) with(r gateway.AccessRequest) gateway.AccessRequest {
	b := p.base
	b.Action, b.Command, b.Classes, b.ApprovalGranted, b.Query = r.Action, r.Command, r.Classes, r.ApprovalGranted, r.Query
	return b
}

func (p agentPDP) Decide(r gateway.AccessRequest) gateway.Decision { return p.Policy.Decide(p.with(r)) }

func (p agentPDP) QueryProfile(r gateway.AccessRequest) gateway.QueryProfile {
	return p.Policy.QueryProfile(p.with(r))
}

// newAgentPDP is the PDP of an agent on a site with the preset digitalocean. Its
// policies are those the server sends a gateway: the binding of the sponsor and
// every built-in policy, compiled with all resource types.
func newAgentPDP(tb testing.TB) agentPDP {
	tb.Helper()
	user, agentID, siteID := uuid.New(), uuid.New(), uuid.New()
	preset, ok := presets.Lookup("digitalocean")
	require.True(tb, ok)
	set, text, err := serverpolicy.Compile(serverpolicy.Snapshot{
		Resources: []serverpolicy.SnapshotResource{{ID: siteID, Name: "cloud", Type: "site", Preset: preset.Name, ApprovalClasses: preset.Approval}},
		Bindings:  []serverpolicy.SnapshotBinding{{ID: uuid.New(), SubjectType: "user", SubjectID: user, ResourceIDs: []uuid.UUID{siteID}}},
		Agents:    []serverpolicy.SnapshotAgent{{ID: agentID, SponsorID: user, Status: "active"}},
	})
	require.NoError(tb, err)
	ents, err := set.EntitiesJSON()
	require.NoError(tb, err)
	p, err := gateway.CompilePolicy(&gatewayv1.Snapshot{Version: "bench", EntitiesJson: ents, CedarPolicies: text,
		Resources: []*gatewayv1.Resource{{Id: siteID.String(), Name: "cloud", Type: "site", ConfigJson: []byte(`{"preset":"digitalocean"}`)}}})
	require.NoError(tb, err)
	r, ok := p.Resource("cloud")
	require.True(tb, ok)
	return agentPDP{Policy: p, base: gateway.AccessRequest{Resource: r, Kind: gateway.KindHTTP, IP: netip.MustParseAddr("198.51.100.7"),
		User: gateway.User{ID: user, Agent: &gateway.Agent{ID: agentID, RunID: uuid.New()}}}}
}

// newL3Bench compares the proxy of an agent's session on a site with the preset
// digitalocean (each request classified, decided and charged to a budget) with
// the proxy of a session no rule applies to. Masking of the answers has a
// budget of its own (TestHotPathMaskJSON) and is off.
func newL3Bench(tb testing.TB) *proxyBench {
	tb.Helper()
	const path = "/v2/droplets?page=2&per_page=50"
	free := newProxyBench(tb)
	answer := strings.Repeat("x", 1024)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, answer) }))
	tb.Cleanup(up.Close)
	s, _ := session(up)
	hooks := gateway.SessionHooks{PDP: newAgentPDP(tb), Limits: &gateway.AgentLimits{MaxQueries: 1 << 30}}
	rules, ok := sitequery.ForPreset("digitalocean")
	require.True(tb, ok)
	p, err := New(s, Config{Upstream: plainUpstream(), Guard: siteGuard(s, hooks, "digitalocean"), Hooks: hooks, BodyField: rules.BodyField,
		Budget:    SharedLimiter(uuid.New(), Budget{PerHour: 1 << 40, PerMinute: 1 << 40}),
		Injection: InjectionFor(gateway.Secret{Kind: "api_key", Value: []byte("bench-credential")})})
	require.NoError(tb, err)
	front := httptest.NewServer(p)
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}}
	tb.Cleanup(func() { client.CloseIdleConnections(); front.Close(); _ = p.Close() })
	req, err := http.NewRequestWithContext(tb.Context(), http.MethodDelete, front.URL+"/v2/droplets/1", nil)
	require.NoError(tb, err)
	res, err := client.Do(req)
	require.NoError(tb, err)
	_ = res.Body.Close()
	require.Equal(tb, http.StatusForbidden, res.StatusCode, "the policy decides the requests")
	b := &proxyBench{via: client, direct: free.via, viaURL: front.URL + path, directURL: free.viaURL + path}
	b.added(tb, hotWarmup)
	return b
}

// BenchmarkHTTPProxyL3 repeats a GET as an agent through a proxy that checks
// every request and through one that checks none, interleaved; it reports the
// p50 and p99 the check adds. TestHotPathHTTPProxyL3 holds the budget.
func BenchmarkHTTPProxyL3(b *testing.B) {
	pb := newL3Bench(b)
	var free, checked []time.Duration
	b.ReportAllocs()
	for b.Loop() {
		free = append(free, pb.get(b, pb.direct, pb.directURL))
		checked = append(checked, pb.get(b, pb.via, pb.viaURL))
	}
	b.ReportMetric(float64(hotpath.Pct(checked, 50)-hotpath.Pct(free, 50))/1e3, "added-p50-µs")
	b.ReportMetric(float64(hotpath.Pct(checked, 99)-hotpath.Pct(free, 99))/1e3, "added-p99-µs")
}

// TestHotPathHTTPProxyL3 holds the p50 the check adds at budgetL3 over
// hotSamples interleaved requests, in one of hotpath.Attempts attempts. It runs
// only with HOT_BUDGET=1 (make bench-hot) and alone.
func TestHotPathHTTPProxyL3(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	pb := newL3Bench(t)
	hotpath.BestOf(t, func() (bool, string) {
		p50, p99, _ := pb.added(t, hotSamples)
		return p50 <= budgetL3, fmt.Sprintf("the check adds p50 %v p99 %v (budget p50 %v)", p50, p99, budgetL3)
	})
}
