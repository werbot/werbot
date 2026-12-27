package esconnector

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// TestUnansweredIntegration: a request that waits for its reply when the
// session ends has one line that says so.
func TestUnansweredIntegration(t *testing.T) {
	base := esStand(t)
	standAccounts(t, base)
	secret := passwordSecret(standPassword)
	for name, end := range map[string]func(*gw){
		"client leaves": func(g *gw) { _ = g.cli.Close() },
		"session ended": func(g *gw) { g.stop() },
	} {
		t.Run(name, func(t *testing.T) {
			g := serveGW(t, &fakeES{Server: &httptest.Server{URL: base}}, gwOpts{secret: &secret, cfg: func(c *elasticsearchv1.Config) { c.Username = standApp }})
			const path = "/_cluster/health?wait_for_nodes=99&timeout=20s"
			go func() {
				if res, err := g.send(t, "GET", path, ""); err == nil {
					_ = res.Body.Close()
				}
			}()
			require.Eventually(t, func() bool {
				return strings.Contains(string(admin(t, base, "GET", "/_tasks?actions=cluster:monitor/health", "")), "cluster:monitor/health")
			}, 10*time.Second, 50*time.Millisecond)
			end(g)
			_ = g.ended(t)
			es := g.rec.Entries()
			require.Len(t, es, 1)
			require.Equal(t, []string{"allow", dbproxy.NoReply}, []string{es[0].Decision, es[0].Error})
			require.Contains(t, es[0].Text, "/_cluster/health")
			require.Positive(t, es[0].DurationUS)
		})
	}
}
