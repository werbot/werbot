//go:build cluster

package cluster

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connectcli"
)

const (
	// relayPlacements bounds the dials that look for gw1: a ticket picks a
	// random instance (1 in 2 each time), and every dial counts against alice's
	// opens per minute of the relay.
	relayPlacements = 24
	relayDial       = 15 * time.Second // one login over the relay
	// relayRecover bounds the first login after a replica is gone: gw2's
	// tunnel moves to the other replica within ReconnectMax, and a ticket that
	// picked its stale instance waits the 10 s for a stream first.
	relayRecover = 30 * time.Second
)

// relayBearer sends the CLI token of a profile and dials as the stand's
// clients do: names under .werbot.test reach nginx on this host.
type relayBearer struct {
	p    *clientauth.Profile
	next http.RoundTripper
}

func (b relayBearer) RoundTrip(r *http.Request) (*http.Response, error) {
	tok, err := b.p.Token(r.Context())
	if err != nil {
		return nil, err
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+tok)
	return b.next.RoundTrip(r)
}

// relayVia is the relay of pool-a at api, with alice's CLI token from home. The
// pool's own relay_url names the UI host without the stand's port, so the URL
// is built from the API's address.
func relayVia(t testing.TB, home string, api API) connectcli.Endpoint {
	t.Helper()
	p, err := clientauth.Current(home, func(string) string { return "" })
	require.NoError(t, err)
	hc := &http.Client{Transport: relayBearer{p, st.NewAPI(api.BaseURL, "").HTTP.Transport}}
	return connectcli.Endpoint{RelayURL: "ws" + strings.TrimPrefix(api.BaseURL, "http") + "/v1/ssh/" + st.PoolID.String(), HTTPClient: connectcli.RelayClient(api.BaseURL, hc)}
}

// sshOver logs in as alice to target over the relay of ep, with the pool's host key pinned.
func sshOver(ctx context.Context, ep connectcli.Endpoint) (*gossh.Client, error) {
	return connectcli.DialSSH(ctx, ep, &gossh.ClientConfig{User: "alice+target", Auth: []gossh.AuthMethod{gossh.PublicKeys(st.Key)},
		HostKeyCallback: gossh.FixedHostKey(st.HostKey)})
}

// hostnameOver is "hostname" on target over the relay of ep.
func hostnameOver(ep connectcli.Endpoint) error {
	ctx, cancel := context.WithTimeout(context.Background(), relayDial)
	defer cancel()
	c, err := sshOver(ctx, ep)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	out, code, err := run(c, "hostname")
	if err != nil || out != "target\n" || code != 0 {
		return fmt.Errorf("hostname: %q, code %d, %v", out, code, err)
	}
	return nil
}

// sshStreams is werbot_relay_streams{kind="ssh"} of server1 and server2.
func sshStreams(t testing.TB) [2]int64 {
	t.Helper()
	var n [2]int64
	for i, svc := range []string{"server1", "server2"} {
		n[i] = Metric(t, st.Addr(t, svc, 9100), "werbot_relay_streams", "kind", "ssh")
	}
	return n
}

// relayShellOn opens a shell over the relay of ep, which reaches server2 only
// (nginx :8082), on gw1 (tunnel on server1): server1 and server2 then each hold
// one ssh stream. A ticket picks a random instance; a shell that landed on gw2
// is closed, its session and streams are waited out, and the dial repeats. The
// client closes with the test.
func relayShellOn(t *testing.T, ep connectcli.Endpoint) (*gossh.Client, *Shell) {
	t.Helper()
	var landed []string
	for range relayPlacements {
		ctx, cancel := context.WithTimeout(t.Context(), relayDial)
		c, err := sshOver(ctx, ep)
		cancel()
		require.NoError(t, err)
		sh := OpenShell(t, c)
		sh.Mark(t, "relay")
		var host string
		require.NoError(t, st.DB.QueryRow(context.Background(), `SELECT gi.hostname FROM session s JOIN gateway_instance gi ON gi.id = s.gateway_instance_id
			WHERE s.transport = 'relay' AND s.ended_at IS NULL ORDER BY s.started_at DESC LIMIT 1`).Scan(&host))
		streams := sshStreams(t)
		if host == "gw1" && streams == [2]int64{1, 1} {
			t.Cleanup(func() { _ = c.Close() })
			return c, sh
		}
		landed = append(landed, fmt.Sprintf("%s %v", host, streams))
		_ = c.Close()
		require.Eventually(t, func() bool { return openRelaySessions(t) == 0 }, 15*time.Second, 100*time.Millisecond, "the session on %s ended", host)
		waitStreams(t, [2]int64{}, "the streams of the try that landed on "+host+" are gone")
	}
	t.Fatalf("the relay did not reach gw1 through server2 in %d dials: landed on %v", relayPlacements, landed)
	return nil, nil
}

// openRelaySessions counts the sessions that came over the relay and are still open.
func openRelaySessions(t testing.TB) (n int) {
	t.Helper()
	require.NoError(t, st.DB.QueryRow(context.Background(), `SELECT count(*) FROM session WHERE transport = 'relay' AND ended_at IS NULL`).Scan(&n))
	return n
}

// waitStreams waits for the counts of ssh relay streams of server1 and server2.
func waitStreams(t *testing.T, want [2]int64, msg string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) { assert.Equal(c, want, sshStreams(t)) }, 10*time.Second, 100*time.Millisecond, msg)
}

// TestScenarioRelayAcrossReplicas: SSH through the server's relay works behind
// nginx and werbot web (one login). A client on server2 (nginx :8082: werbot web
// picks a replica per connection and can keep one for all the tries) whose gateway tunnel is on server1
// holds one stream on each replica; stopping server2 drops it within
// RelayCloseMax, with no stream or session left on server1, a new login through
// nginx reaches the gateway within relayRecover, and the counts are 0 at the
// end. The stand is restored also after a failure.
func TestScenarioRelayAcrossReplicas(t *testing.T) {
	st.Healthy(t)
	ctx := context.Background()
	home := cliHome(t, st.Edge, st.Edge.BaseURL)
	t.Cleanup(func() {
		_, err := st.Compose(ctx, "start", "server2")
		assert.NoError(t, err)
		st.Healthy(t)
	})
	require.NoError(t, hostnameOver(relayVia(t, home, st.UI)), "nginx, werbot web, a server replica")
	waitStreams(t, [2]int64{}, "no ssh stream is open before the scenario")

	c, sh := relayShellOn(t, relayVia(t, home, st.B)) // the client on server2, the tunnel on server1
	var ip string
	require.NoError(t, st.DB.QueryRow(ctx, `SELECT host(client_ip) FROM session WHERE transport = 'relay' AND ended_at IS NULL ORDER BY started_at DESC LIMIT 1`).Scan(&ip))
	// the stand cannot tell this host's address from the bridge gateway's: only the proxies are excluded
	assert.NotContains(t, []string{IPNginx, IPWeb1, IPWeb2, IPServer1, IPServer2}, ip, "the client's address, not a proxy's")

	dropped := make(chan time.Time, 1)
	go func() { _ = c.Wait(); dropped <- time.Now() }()
	stopped := time.Now()
	_, err := st.Compose(ctx, "stop", "server2")
	require.NoError(t, err)
	var at time.Time
	select {
	case at = <-dropped: // a stop that took long may have the drop ready as well as the timer
	default:
		select {
		case at = <-dropped:
		case <-time.After(max(0, RelayCloseMax-time.Since(stopped))):
			t.Fatalf("the relayed session outlives the stopped replica by %s; output:\n%s", RelayCloseMax, sh.Output())
		}
	}
	t.Logf("the client saw the drop %s after the start of the stop", at.Sub(stopped))
	assert.LessOrEqual(t, at.Sub(stopped), RelayCloseMax, "the client saw the drop")

	edge := relayVia(t, home, st.Edge)
	var tries atomic.Int32
	require.Eventually(t, func() bool { tries.Add(1); return hostnameOver(edge) == nil }, relayRecover, time.Second, "a new login through nginx with one replica")
	t.Logf("the first login after the stop needed %d tries", tries.Load())

	// before server2 and Healthy: Healthy restarts the gateways, which would end what leaked
	server1 := st.Addr(t, "server1", 9100)
	require.Eventually(t, func() bool {
		n, err := ReadMetric(server1, "werbot_relay_streams", "kind", "ssh")
		return err == nil && n == 0
	}, RelayCloseMax, 100*time.Millisecond, "the bridge on server1 is gone")
	require.Eventually(t, func() bool { return openRelaySessions(t) == 0 }, UploadDrain, 100*time.Millisecond, "the session ended")

	_, err = st.Compose(ctx, "start", "server2")
	require.NoError(t, err)
	st.Healthy(t)
	waitStreams(t, [2]int64{}, "every ssh relay stream is gone")
}
