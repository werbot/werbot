//go:build compat

package compat

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/test/cluster"
)

const (
	relayAnswerMax = 2 * time.Second  // an old pool answers 404 at once, not after the 10 s wait for a gateway stream
	refusalWait    = 30 * time.Second // a restarted gateway reaches its first Connect
	offlineWait    = 60 * time.Second // an instance goes offline 45 s after its last heartbeat
	liftedWait     = 90 * time.Second // a refused gateway retries after at most 30 s, then connects and sends a heartbeat
)

// requireVersioned skips a test that needs the version policy of the server:
// a dev build has none, and compat-ee runs the server of an Enterprise
// candidate without COMPAT_SERVER_VERSION (Ruling C9).
func requireVersioned(t *testing.T) {
	t.Helper()
	if serverVersion() == devVersion {
		t.Skip("COMPAT_SERVER_VERSION is not set: run make compat")
	}
}

// pool is the pool id as the API lists it.
func pool(t testing.TB, id string) *werbotv1.Gateway {
	t.Helper()
	res, err := st.Edge.Gateways.ListGateways(context.Background(), connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	require.NoError(t, err)
	for _, g := range res.Msg.GetGateways() {
		if g.GetId() == id {
			return g
		}
	}
	t.Fatalf("pool %s is not listed", id)
	return nil
}

// instance is the instance of pool with hostname host, nil when there is none.
func instance(t testing.TB, poolID, host string) *werbotv1.GatewayInstance {
	t.Helper()
	for _, in := range pool(t, poolID).GetInstances() {
		if in.GetHostname() == host {
			return in
		}
	}
	return nil
}

// online reports whether the instance host of pool poolID is online.
func online(t testing.TB, poolID, host string) bool {
	t.Helper()
	in := instance(t, poolID, host)
	return in != nil && in.GetOnline()
}

// TestCompatVersionStatus: both instances are online and the server rates
// them by their rank: N-1 "ok", N-2 "deprecated".
func TestCompatVersionStatus(t *testing.T) {
	requireVersioned(t)
	begin(t)
	for gw := range gatewayPorts {
		in := instance(t, st.PoolID.String(), gw)
		require.NotNil(t, in, "instance %s", gw)
		assert.True(t, in.GetOnline(), "%s online", gw)
		assert.Equal(t, release, in.GetVersion(), "%s version", gw)
		assert.Equal(t, statusOfRank[rank], in.GetVersionStatus(), "%s version_status at rank N-%d", gw, rank)
	}
}

// TestCompatRelayDoesNotBreakOldGateway: pool-a has the relay on, but its
// gateways do not report ssh-relay, so the server answers 404 at once and
// SSH through the gateway ports keeps working. Positive controls: the pool
// reports the relay and its URL, and a request without a token reaches the
// handler and gets 401, so the 404 of the CLI's token is not a missing route
// or a failed login.
//
// The relay arrived in 1.3.0, so the test runs only against older gateways.
func TestCompatRelayDoesNotBreakOldGateway(t *testing.T) {
	requireVersioned(t)
	if !predatesRelay(release) {
		t.Skipf("COMPAT_FROM v%s already serves the SSH relay", release)
	}
	begin(t)
	relayOn(t)
	for gw := range gatewayPorts {
		in := instance(t, st.PoolID.String(), gw)
		require.NotNil(t, in, "instance %s", gw)
		require.True(t, in.GetOnline(), "%s online", gw)
		require.NotContains(t, in.GetConnectors(), "ssh-relay", "%s reports the relay capability", gw)
	}

	path := "/v1/ssh/" + st.PoolID.String()
	code, _ := dialStatus(t, &http.Client{}, path)
	require.Equal(t, http.StatusUnauthorized, code, "the endpoint answers a request without a token")
	code, took := dialStatus(t, cluster.ProfileHTTP(t, home), path)
	assert.Equal(t, http.StatusNotFound, code, "relay to a pool without ssh-relay")
	assert.Less(t, took, relayAnswerMax, "the 404 comes before any wait for a gateway stream")
	requireExec(t, target, "id")
}

// relayOn requires pool-a to have the relay on, as every pool created after
// the upgrade has it (a pool from before has it off, which would make the 404
// below prove nothing), and to report its URL.
func relayOn(t *testing.T) {
	t.Helper()
	id := st.PoolID.String()
	g := pool(t, id)
	require.True(t, g.GetRelay(), "relay of pool-a")
	require.True(t, strings.HasSuffix(g.GetRelayUrl(), "/v1/ssh/"+id), "relay_url %q", g.GetRelayUrl())
}

// dialStatus opens the relay WebSocket at path of the Edge with hc and
// returns the status of the refusal and how long the answer took. An opened
// relay fails the test.
func dialStatus(t *testing.T, hc *http.Client, path string) (int, time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*relayAnswerMax+10*time.Second) // past the 10 s wait: a hang shows in the duration
	defer cancel()
	start := time.Now()
	c, resp, err := websocket.Dial(ctx, st.Edge.BaseURL+path, &websocket.DialOptions{HTTPClient: hc}) //nolint:bodyclose // Dial owns the handshake body
	took := time.Since(start)
	if err == nil {
		_ = c.CloseNow()
		t.Fatalf("the relay opened on %s", path)
	}
	require.NotNil(t, resp, "no handshake answer: %v", err)
	return resp.StatusCode, took
}

// TestCompatPolicyLifted: with the minimum raised to the server's version a
// restarted gw2 is refused (its log carries the refusal, the instance goes
// offline); with the minimum back, gw2 connects again without a restart.
// Positive control: gw2 is online before the minimum is raised.
func TestCompatPolicyLifted(t *testing.T) {
	requireVersioned(t)
	begin(t)
	ctx, poolA := context.Background(), st.PoolID.String()
	var original string
	require.NoError(t, st.DB.QueryRow(ctx, "SELECT gateway_min_version FROM installation").Scan(&original))
	t.Cleanup(func() {
		setMinVersion(t, original)
		st.Healthy(t)
	})
	require.True(t, online(t, poolA, "gw2"), "gw2 is online under the default policy")

	want := refusal(release, serverVersion())
	seen := strings.Count(composeLogs(t, "gw2"), want)
	setMinVersion(t, serverVersion())
	_, err := st.Compose(ctx, "restart", "gw2")
	require.NoError(t, err)
	started := st.Container(t, "gw2").StartedAt
	require.True(t, within(refusalWait, func() bool { return strings.Count(composeLogs(t, "gw2"), want) > seen }), "gw2 did not log %q", want)
	require.True(t, within(offlineWait, func() bool { return !online(t, poolA, "gw2") }), "the refused gw2 is still online")

	setMinVersion(t, original)
	require.True(t, within(liftedWait, func() bool { return online(t, poolA, "gw2") }), "gw2 did not connect after the minimum was lowered")
	assert.True(t, started.Equal(st.Container(t, "gw2").StartedAt), "gw2 came back without a restart")
	requireExec(t, target, "id")
}

// setMinVersion writes installation.gateway_min_version, as an operator does by SQL.
func setMinVersion(t testing.TB, v string) {
	t.Helper()
	_, err := st.DB.Exec(context.Background(), "UPDATE installation SET gateway_min_version = $1", v)
	require.NoError(t, err)
}

// composeLogs is the whole log of service so far.
func composeLogs(t testing.TB, service string) string {
	t.Helper()
	out, err := st.Compose(context.Background(), "logs", "--no-color", service)
	require.NoError(t, err)
	return out
}
