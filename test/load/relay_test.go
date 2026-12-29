//go:build load

package load

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/relay"
	"github.com/werbot/werbot/test/cluster"
)

const (
	relayLine  = 5 * time.Second // every terminal writes one line this often
	relaySteps = time.Minute     // the relay metrics reach the terminal count within this
	relayPath  = "/api/terminal?resource=load-target&cols=80&rows=24"
)

// l5Relays: with gw2 stopped, *relays terminals of server2 reach the host
// target through the only gateway, so every terminal is a browser stream on
// server2 and a bridge on server1 (10 §8.3 L5). They stay *relayHold with one
// line every 5 s. werbot_relay_streams is the count on both replicas, no
// stream is rejected for the limit, RSS is within the §10.1 budgets.
func l5Relays(t *testing.T) {
	target, setOutput := useTarget(t)
	setOutput(0)
	users := relayUsers(t, "relay", target, *relays) // long before their terminals: the gateway needs the bindings
	ctx, stop := context.WithCancel(t.Context())
	samples := sampleEvery(ctx, t, st) // gw2 is resolved here, before it stops
	srv1, srv2 := oneGateway(t)        // its cleanup runs after the terminals close

	var conns []*websocket.Conn
	t.Cleanup(func() {
		for _, c := range conns {
			_ = c.CloseNow()
		}
	})
	for i := range *relays {
		c, err := cluster.DialWSConn(users[i/relay.MaxUserStreams], relayPath)
		require.NoError(t, err, "terminal %d", len(conns)+1)
		conns = append(conns, c)
	}
	n := int64(*relays)
	streams := func() (browsers, bridges int64) {
		browsers, _ = cluster.ReadMetric(srv2, "werbot_relay_streams")
		bridges, _ = cluster.ReadMetric(srv1, "werbot_relay_streams")
		return browsers, bridges
	}
	if !assert.Eventually(t, func() bool { b, g := streams(); return b == n && g == n }, relaySteps, time.Second) {
		b, g := streams()
		t2, _ := cluster.ReadMetric(srv2, "werbot_tunnel_streams")
		t1, _ := cluster.ReadMetric(srv1, "werbot_tunnel_streams")
		t.Fatalf("relay streams on both replicas: server2 %d, server1 %d of %d; tunnel streams server2 %d, server1 %d", b, g, n, t2, t1)
	}

	hold, release := context.WithCancel(t.Context())
	defer release()
	broken := holdTerminals(hold, conns)
	time.Sleep(*relayHold)
	// read before release: a Read whose context ends closes its terminal
	browsers, bridges := streams() // still open after the hold: no terminal was closed by a replica
	release()
	broken.wg.Wait()
	stop()
	all := <-samples

	Report(t, "L5", "terminals broken during the hold", "0", fmt.Sprint(broken.errs.Load()), broken.errs.Load() == 0)
	Report(t, "L5", "werbot_relay_streams server2 / server1", fmt.Sprintf("%d / %d", n, n), fmt.Sprintf("%d / %d", browsers, bridges), browsers == n && bridges == n)
	rejected := relayRejects(t, srv1, "reason", "limit") + relayRejects(t, srv2, "reason", "limit")
	Report(t, "L5", "werbot_relay_rejected_total{reason=\"limit\"}", "0", fmt.Sprint(rejected), rejected == 0)
	reportRSS(t, "L5", all, "gw1", GatewayBudget)
	reportRSS(t, "L5", all, "server1", ServerBudget)
	reportRSS(t, "L5", all, "server2", ServerBudget)
}

// oneGateway stops gw2 until the end of the test and returns the metrics
// addresses of server1, which then holds the only tunnel, and server2.
func oneGateway(t *testing.T) (srv1, srv2 string) {
	t.Helper()
	t.Cleanup(func() { st.Healthy(t) })
	srv1, srv2 = st.Addr(t, "server1", 9100), st.Addr(t, "server2", 9100)
	_, err := st.Compose(context.Background(), "stop", "gw2")
	require.NoError(t, err)
	require.Eventually(t, func() bool { n, err := cluster.ReadMetric(srv2, "werbot_tunnel_streams"); return err == nil && n == 0 },
		cluster.RestoreMax, time.Second, "server2 holds no tunnel after gw2 stopped")
	// a ticket picks any instance seen within 45 s (TerminalTarget): until gw2
	// leaves that window, half the terminals wait for a stopped gateway
	require.Eventually(t, func() bool {
		var n int
		err := st.DB.QueryRow(context.Background(), `SELECT count(*) FROM gateway_instance
			WHERE gateway_id = $1 AND hostname <> 'gw1' AND last_seen_at > now() - interval '45 seconds'`, st.PoolID).Scan(&n)
		return err == nil && n == 0
	}, time.Minute, time.Second, "gw1 is the only online instance of the pool")
	return srv1, srv2
}

// relayUsers is alice and as many members <name>-<i> with access to target as n
// streams of server2 need: one person holds at most relay.MaxUserStreams there.
// The base URL of each is server2; the RPC clients of the members stay on Edge.
func relayUsers(t *testing.T, name string, target uuid.UUID, n int) []cluster.API {
	users := []cluster.API{st.B}
	for i := 1; i*relay.MaxUserStreams < n; i++ {
		m := st.AddMember(t, fmt.Sprintf("%s-%d@example.com", name, i), werbotv1.Role_ROLE_MEMBER)
		me, err := m.Auth.GetSession(t.Context(), connect.NewRequest(&werbotv1.GetSessionRequest{}))
		require.NoError(t, err)
		_, err = st.Edge.Access.CreateBinding(t.Context(), connect.NewRequest(&werbotv1.CreateBindingRequest{
			SubjectType: "user", SubjectId: me.Msg.GetUser().GetId(), ResourceId: target.String(),
		}))
		require.NoError(t, err)
		m.BaseURL = st.B.BaseURL
		users = append(users, m)
	}
	return users
}

// relayRejects is werbot_relay_rejected_total{labels} of the replica at addr, of
// every reason without labels: 0 while the counter has no series (no reject yet).
func relayRejects(t *testing.T, addr string, labels ...string) int64 {
	n, err := cluster.ReadMetric(addr, "werbot_relay_rejected_total", labels...)
	if errors.Is(err, cluster.ErrNoSeries) {
		return 0
	}
	require.NoError(t, err)
	return n
}

// held is the terminals of holdTerminals: errs counts the terminals that failed before the hold ended.
type held struct {
	wg   sync.WaitGroup
	errs atomic.Int64
}

// holdTerminals reads every terminal (a replica pings it and closes it when it
// does not answer) and writes one line to all of them every relayLine until ctx ends.
func holdTerminals(ctx context.Context, conns []*websocket.Conn) *held {
	h := &held{}
	for _, c := range conns {
		h.wg.Go(func() { h.drain(ctx, c) })
	}
	h.wg.Go(func() { h.writeLines(ctx, conns) })
	return h
}

// drain reads c until it fails; a failure before ctx ends is a broken terminal.
func (h *held) drain(ctx context.Context, c *websocket.Conn) {
	for {
		if _, _, err := c.Read(ctx); err != nil {
			if ctx.Err() == nil {
				h.errs.Add(1)
			}
			return
		}
	}
}

func (h *held) writeLines(ctx context.Context, conns []*websocket.Conn) {
	tick := time.NewTicker(relayLine)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		for _, c := range conns {
			if err := c.Write(ctx, websocket.MessageBinary, []byte("echo l5\r")); err != nil && ctx.Err() == nil {
				h.errs.Add(1)
			}
		}
	}
}
