package app

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// With the memory for commands used up kubectl exec is refused with a text, and leaves no
// session; an ssh, a database and a kubectl get session still open, and a command runs
// again once there is memory.
func TestKubeExecFull(t *testing.T) {
	k := startKubeExec(t)
	k.addResource(t, "box", "ssh")
	_, url := dbtest.New(t)
	pc, err := pgconn.ParseConfig(url)
	require.NoError(t, err)
	k.createResource(t, k.gatewayID, "pg", "postgres", &postgresv1.Config{Host: pc.Host, Port: uint32(pc.Port),
		Database: pc.Database, Username: pc.User, Sslmode: "disable"}, pc.Password, true)
	k.resourceReady(t, "box")
	k.resourceReady(t, "pg")
	cfg := k.front(t)

	held := k.fill(t)
	for _, protocol := range []string{"WebSocket", "SPDY"} {
		err := kubectlExec(t, cfg, protocol, remotecommand.StreamOptions{Stdout: io.Discard}, "greet")
		require.ErrorContains(t, err, "werbot: too many commands run on this gateway, try again later", protocol)
	}
	for _, r := range k.execs() {
		assert.NotContains(t, r.Query, "greet", "the cluster saw none")
	}
	assert.Zero(t, k.count(t, "SELECT count(*) FROM session WHERE resource_id = $1 AND command = 'greet'", k.prod), "nor is there a session of one")

	out, _ := k.exec(t, k.gwSSH, "alice+box", "echo ok")
	assert.Equal(t, "ok\n", out, "ssh")
	conn := k.pgConnect(t, "pg:"+strconv.Itoa(int(pc.Port)), pc.Database)
	assert.NoError(t, conn.Ping(context.Background()), "the database")
	require.NoError(t, conn.Close(context.Background()))
	assert.Equal(t, http.StatusOK, k.list(t, k.front(t).BearerToken), "kubectl get in a new session")
	_, status := k.upgrade(t, cfg, "websocket")
	assert.Equal(t, http.StatusServiceUnavailable, status, "it was full all the time")

	for _, c := range held {
		_ = c.Close()
	}
	require.Eventually(t, func() bool {
		return execCode(kubectlExec(t, cfg, "SPDY", remotecommand.StreamOptions{Stdout: io.Discard}, "greet")) == 3
	}, settle, 50*time.Millisecond)
}

// fill opens commands whose client does not go on, 32 in a session, until the gateway has
// no memory for one over SPDY and then none for the smaller one over WebSocket.
func (k *execStack) fill(t *testing.T) (held []net.Conn) {
	t.Helper()
	protocols := []string{"SPDY/3.1", "websocket"}
	for range 20 {
		cfg := k.front(t)
		for range 32 {
			c, status := k.upgrade(t, cfg, protocols[0])
			if status == http.StatusSwitchingProtocols {
				held = append(held, c)
				continue
			}
			require.Equal(t, http.StatusServiceUnavailable, status)
			if protocols = protocols[1:]; len(protocols) == 0 {
				require.NotEmpty(t, held)
				return held
			}
		}
	}
	t.Fatalf("%d commands and no end", len(held))
	return nil
}

// upgrade asks for a command over protocol, and does no more on its connection.
func (k *execStack) upgrade(t *testing.T, cfg *rest.Config, protocol string) (net.Conn, int) {
	t.Helper()
	host := strings.TrimPrefix(cfg.Host, "https://")
	c, err := tls.Dial("tcp", k.fronts[0], &tls.Config{RootCAs: k.roots, ServerName: host, MinVersion: tls.VersionTLS12}) //nolint:noctx // loopback
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	r, err := http.NewRequest(http.MethodGet, cfg.Host+execPath+"?command=wait&container=app&stdout=true", http.NoBody) //nolint:noctx // its connection ends it
	require.NoError(t, err)
	r.Header = http.Header{"Authorization": {"Bearer " + cfg.BearerToken}, "Connection": {"Upgrade"}, "Upgrade": {protocol},
		"X-Stream-Protocol-Version": {"v4.channel.k8s.io"}, "Sec-Websocket-Protocol": {"v5.channel.k8s.io"},
		"Sec-Websocket-Version": {"13"}, "Sec-Websocket-Key": {"dGhlIHNhbXBsZSBub25jZQ=="}}
	require.NoError(t, r.Write(c))
	res, err := http.ReadResponse(bufio.NewReader(c), r)
	require.NoError(t, err)
	_ = res.Body.Close()
	return c, res.StatusCode
}
