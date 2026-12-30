//go:build unix

package cli

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// relayedRun is a harness whose one ssh resource "db" is behind a relay only.
func relayedRun(t *testing.T) (*harness, *relayedPool, *lockedBuffer) {
	t.Helper()
	h := newHarness(t)
	useAgentServer(t, h)
	p := startRelayedPool(t, h)
	h.resources = []*werbotv1.AccessibleResource{p.resource("db", "ssh")}
	errOut := &lockedBuffer{}
	h.env.Stderr = errOut
	return h, p, errOut
}

// The child's ssh reaches a pool that only the relay reaches; the gateway's
// host key is checked under the name of the relayed pool.
func TestAgentRunRelaySSH(t *testing.T) {
	h, p, errOut := relayedRun(t)
	require.NoError(t, h.run("agent", "run", "--agent", "ops", "--", "ssh", "db", "id"), errOut)
	assert.Equal(t, "relayed\n", h.out.String())
	assert.Len(t, p.seen(), 1)

	h.out.Reset()
	h.resources[0].HostKey = string(ssh.MarshalAuthorizedKey(newPub(t)))
	require.Error(t, h.run("agent", "run", "--agent", "ops", "--", "ssh", "db", "id"))
	assert.Empty(t, h.out.String(), "another host key ends the login")
	assert.Contains(t, errOut.String(), "Host key verification failed")
}

// A pool with an SSH address is still reached there; the relay is the last way.
func TestAgentRunRelayLast(t *testing.T) {
	h, p, errOut := relayedRun(t)
	h.resources[0].SshAddress = p.gateway
	require.NoError(t, h.run("agent", "run", "--agent", "ops", "--", "ssh", "db", "id"), errOut)
	assert.Equal(t, "relayed\n", h.out.String())
	assert.Empty(t, p.seen())
}

// A pool whose WebSocket URL does not answer is reached over the relay.
func TestAgentRunRelayAfterWebSocket(t *testing.T) {
	h, p, errOut := relayedRun(t)
	h.resources[0].WsUrl = "ws://127.0.0.1:1/v1/ssh"
	require.NoError(t, h.run("agent", "run", "--agent", "ops", "--", "ssh", "db", "id"), errOut)
	assert.Equal(t, "relayed\n", h.out.String())
	assert.Len(t, p.seen(), 1)
}

// After the interrupt the child has killAfter to clean up; its ssh still
// reaches the gateway in that time. The first start of a new executable can take
// a second on a loaded Mac, so the wrapper runs once before the interrupt.
func TestAgentRunRelayAfterInterrupt(t *testing.T) {
	h, p, errOut := relayedRun(t)
	marker := filepath.Join(t.TempDir(), "started")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- h.runCtx(ctx, "agent", "run", "--agent", "ops", "--", "sh", "-c",
			"trap 'ssh db id; exit 0' INT; ssh -V 2>/dev/null; : > "+marker+"; while :; do sleep 0.05; done")
	}()
	require.Eventually(t, func() bool { _, err := os.Stat(marker); return err == nil }, 10*time.Second, 10*time.Millisecond)
	assert.Empty(t, p.seen())
	cancel()
	<-done
	assert.Equal(t, "relayed\n", h.out.String(), errOut)
	assert.Len(t, p.seen(), 1)
}

// The run token signs in to the relay from the parent only: it is not in the
// child's environment and arguments, the run directory or the output.
func TestAgentRunRelayNoToken(t *testing.T) {
	h, p, errOut := relayedRun(t)
	script := `env; ps -ww -o args= -p $$; dir=$(dirname "$(dirname "$(command -v ssh)")"); find "$dir" -type f -exec cat {} +; ssh -v db id 2>&1`
	require.NoError(t, h.run("agent", "run", "--agent", "ops", "--", "sh", "-c", script), errOut)
	out := h.out.String()
	require.Contains(t, out, "\nrelayed\n")
	require.Len(t, p.seen(), 1)
	token, ok := strings.CutPrefix(p.seen()[0], "Bearer ")
	require.True(t, ok)
	require.Len(t, strings.Split(token, "."), 3, "the relay saw the run token")
	for _, secret := range []string{token, strings.Split(token, ".")[1], "sponsor-token", "sponsor-refresh"} {
		assert.NotContains(t, out, secret)
		assert.NotContains(t, errOut.String(), secret)
	}
	assert.NotContains(t, out, "Bearer")
	assert.Regexp(t, `Host db\n  HostName 127\.0\.0\.1\n  Port \d+\n  HostKeyAlias werbot-relay-[0-9a-f-]{36}\n  User alice\+db\n`, out)
	assert.NotContains(t, out, p.url)
}

// A relay that refuses the run gets one request per ssh, and the reason is
// printed once.
func TestAgentRunRelayRefused(t *testing.T) {
	h, p, errOut := relayedRun(t)
	p.refuseWith("agent is frozen: permission denied")
	require.Error(t, h.run("agent", "run", "--agent", "ops", "--", "sh", "-c", "ssh db id; ssh db id"))
	assert.Len(t, p.seen(), 2)
	assert.Equal(t, 1, strings.Count(errOut.String(), "the server refused the agent run: the agent is frozen (403)"), errOut)
}

// The local port of a resource that is not ssh opens through the relay. When
// the server refuses the run, the port closes and nothing is tried again.
func TestAgentRunRelayPorts(t *testing.T) {
	h, p, errOut := relayedRun(t)
	free, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p.port = uint16(free.Addr().(*net.TCPAddr).Port) //nolint:gosec // a port
	require.NoError(t, free.Close())
	h.resources = append(h.resources, p.resource("pg", "postgres"))

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- h.runCtx(ctx, "agent", "run", "--agent", "ops", "--resource", "pg", "--", "sleep", "30")
	}()
	defer func() { cancel(); <-done }()
	addr := "127.0.0.1:" + strconv.Itoa(int(p.port))
	printed := func(text string) {
		t.Helper()
		require.Eventually(t, func() bool { return strings.Contains(errOut.String(), text) }, 10*time.Second, 10*time.Millisecond, "%s", errOut)
	}
	printed("pg → " + addr + " (tcp)\n")
	assert.NotContains(t, errOut.String(), "gateway address is not set")
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	require.NoError(t, c.Close())

	p.refuseWith("agent run is not active: failed precondition")
	printed("werbot connect: pg: relay " + p.url + ": ")
	assert.Contains(t, errOut.String(), "the server refused the agent run: it has ended or is paused (403)\n")
	assert.NotContains(t, errOut.String(), "retrying")
	assert.Len(t, p.seen(), 2)
	_, err = net.Dial("tcp", addr)
	assert.Error(t, err)
}

// A resource without any way to its pool stops the run before the child starts.
func TestAgentRunNoAddress(t *testing.T) {
	h, p, _ := relayedRun(t)
	pg := p.resource("pg", "postgres")
	pg.RelayUrl = ""
	h.resources = append(h.resources, pg)
	err := h.run("agent", "run", "--agent", "ops", "--resource", "pg", "--", "echo", "started")
	assert.EqualError(t, err, "gateway address for pg is not set; ask an admin to set it on the Gateways page")
	assert.Empty(t, h.out.String(), "the child did not start")
	assert.NoDirExists(t, filepath.Join(h.home, "runs"))
}

// atBanner calls f once, when the run prints its banner: the run is set up and
// the child not started yet.
type atBanner struct {
	io.Writer
	f func()
}

func (b *atBanner) Write(p []byte) (int, error) {
	if f := b.f; f != nil && strings.HasPrefix(string(p), "Agent run ") {
		b.f = nil
		f()
	}
	return b.Writer.Write(p)
}

// However the run ends, its loopback port is closed and no connection through
// it is left.
func TestAgentRunRelayEnds(t *testing.T) {
	for name, argv := range map[string][]string{
		"exit":        {"true"},
		"signal":      {"sleep", "30"},
		"start error": {"/missing/command"},
	} {
		t.Run(name, func(t *testing.T) {
			h, p, errOut := relayedRun(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var conn net.Conn
			h.env.Stderr = &atBanner{errOut, func() {
				files, _ := filepath.Glob(filepath.Join(h.home, "runs", "*", "ssh_config"))
				require.Len(t, files, 1)
				raw, err := os.ReadFile(files[0])
				require.NoError(t, err)
				port := regexp.MustCompile(`HostName 127\.0\.0\.1\n  Port (\d+)`).FindSubmatch(raw)
				require.NotNil(t, port, string(raw))
				conn, err = net.Dial("tcp", "127.0.0.1:"+string(port[1]))
				require.NoError(t, err)
				_, err = io.ReadFull(conn, make([]byte, 7)) // SSH-2.0: the gateway answers
				require.NoError(t, err)
				if name == "signal" {
					cancel()
				}
			}}
			err := h.runCtx(ctx, append([]string{"agent", "run", "--agent", "ops", "--"}, argv...)...)
			assert.Equal(t, name != "exit", err != nil, "%v", err)

			require.NotNil(t, conn)
			defer conn.Close() //nolint:errcheck // test
			_, err = net.Dial("tcp", conn.RemoteAddr().String())
			assert.Error(t, err, "the port is closed")
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			_, err = io.Copy(io.Discard, conn)
			assert.NotErrorIs(t, err, os.ErrDeadlineExceeded, "the connection is closed")
			assert.Eventually(t, func() bool { return p.open.Load() == 0 }, 5*time.Second, 10*time.Millisecond, "the relay is left")
			assert.Len(t, p.seen(), 1)
		})
	}
}
