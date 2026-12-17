package connectcli

import (
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/sshdgram"
)

var siteInfo = &sshdgram.ResourceInfo{Type: "site", Kinds: []string{"http", "stream"}, Ports: []sshdgram.Port{{Port: 443}}}

// siteReady waits for the http line of resource and returns the local address.
func (r *running) siteReady(t *testing.T, resource string, port uint16) string {
	t.Helper()
	addr := "127.0.0.1:" + strconv.Itoa(int(port))
	line := resource + " → http://" + addr + " (http)\n"
	require.Eventually(t, func() bool { return strings.Contains(r.stdout.String(), line) },
		5*time.Second, 5*time.Millisecond, "stdout %q, stderr %q", r.stdout.String(), r.stderr.String())
	return addr
}

// roundTrip sends raw on a new connection to addr and returns all it reads
// after a half-close.
func roundTrip(t *testing.T, addr, raw string) string {
	t.Helper()
	c, err := net.Dial("tcp", addr) //nolint:gosec // a loopback test address
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // test client
	require.NoError(t, c.SetDeadline(time.Now().Add(5*time.Second)))
	_, _ = io.WriteString(c, raw)
	_ = c.(*net.TCPConn).CloseWrite()
	got, _ := io.ReadAll(c)
	return string(got)
}

// An http resource prints its URL and a curl line with the session token;
// a request with the token reaches the gateway, one without it is refused
// before any gateway channel opens.
func TestConnectSiteHint(t *testing.T) {
	port := freePortNum(t)
	f, cfg := testSetup(t, siteInfo, strconv.Itoa(int(port))+":grafana")
	r := startRun(t, cfg)
	addr := r.siteReady(t, "grafana", port)
	m := regexp.MustCompile(`curl -H "X-Werbot-Session: (wls_[A-Za-z0-9_-]{43})" http://` + regexp.QuoteMeta(addr) + "/\n").
		FindStringSubmatch(r.stdout.String())
	require.Len(t, m, 2, "stdout %q", r.stdout.String())

	ok := request(addr, SessionHeader+": "+m[1]+"\r\n")
	assert.Equal(t, ok, roundTrip(t, addr, ok), "the request reaches the gateway unchanged")
	assert.Equal(t, int64(1), f.streams.Load())

	assert.Equal(t, refused, roundTrip(t, addr, request(addr)))
	assert.Equal(t, int64(1), f.streams.Load(), "a refused connection opens no gateway session")
	require.Eventually(t, func() bool {
		return strings.Contains(r.stderr.String(), "grafana: local connection refused: invalid session token\n")
	}, 5*time.Second, 5*time.Millisecond)
	assert.NotContains(t, r.stderr.String(), m[1])
}

const childOut = "WERBOT_TEST_EXEC_OUT"

// TestExecChild is the --exec command of TestConnectSiteExec: it sends a
// request with WERBOT_SITE_TOKEN to WERBOT_SITE_URL, writes the token to the
// file in WERBOT_TEST_EXEC_OUT and exits 3 when the request came back.
func TestExecChild(t *testing.T) {
	out := os.Getenv(childOut)
	if out == "" {
		t.Skip("run by TestConnectSiteExec")
	}
	u, err := url.Parse(os.Getenv("WERBOT_SITE_URL"))
	require.NoError(t, err)
	tok := os.Getenv("WERBOT_SITE_TOKEN")
	require.NoError(t, os.WriteFile(out, []byte(tok), 0o600)) //nolint:gosec // the test's temp file
	ok := request(u.Host, SessionHeader+": "+tok+"\r\n")
	if roundTrip(t, u.Host, ok) == ok {
		os.Exit(3)
	}
	os.Exit(1)
}

// --exec gives the URL and the token only to the command's environment,
// returns its exit code and closes the local port when it ends.
func TestConnectSiteExec(t *testing.T) {
	port := freePortNum(t)
	f, cfg := testSetup(t, siteInfo, strconv.Itoa(int(port))+":grafana")
	out := filepath.Join(t.TempDir(), "token")
	t.Setenv(childOut, out)
	cfg.Exec = os.Args[0] + " -test.run=^TestExecChild$"
	r := startRun(t, cfg)
	err := r.wait(t)
	ee, ok := errors.AsType[*exec.ExitError](err)
	require.True(t, ok, "%v; stderr %q", err, r.stderr.String())
	assert.Equal(t, 3, ee.ExitCode(), "the request with the token came back")
	assert.Equal(t, int64(1), f.streams.Load())

	tok, err := os.ReadFile(out) //nolint:gosec // test temp file
	require.NoError(t, err)
	require.Len(t, tok, 47)
	assert.Contains(t, r.stdout.String(), "grafana → http://127.0.0.1:"+strconv.Itoa(int(port))+" (http)\n")
	assert.NotContains(t, r.stdout.String(), "curl", "no token hint with --exec")
	assert.NotContains(t, r.stdout.String(), string(tok))
	assert.NotContains(t, r.stderr.String(), string(tok))
	dialRefused(t, "127.0.0.1:"+strconv.Itoa(int(port)), "the local port closes with the command")
}

func TestConnectExecNeedsOneHTTPResource(t *testing.T) {
	_, err := LoadConfig([]string{"--gateway", "gw.example.test", "--login", "alice", "--known-hosts", "kh", "--exec", "true", "a", "b"}, func(string) string { return "" })
	assert.EqualError(t, err, "--exec needs exactly one http resource")

	port := freePortNum(t)
	f, cfg := testSetup(t, tcpInfo, strconv.Itoa(int(port))+":pg")
	cfg.Exec = "true"
	assert.EqualError(t, startRun(t, cfg).wait(t), "--exec needs exactly one http resource")
	assert.Zero(t, f.streams.Load())
	dialRefused(t, "127.0.0.1:"+strconv.Itoa(int(port)), "the port is closed")
}

// A 6b TCP port refuses another uid before any gateway channel opens and,
// with --once, takes one connection only; without --once it stays as before
// (TestConnectTCP).
func TestConnectTCPPeerAndOnce(t *testing.T) {
	uid := fakePeer(t)
	port := freePortNum(t)
	f, cfg := testSetup(t, tcpInfo, strconv.Itoa(int(port))+":pg")
	cfg.Once = true
	r := startRun(t, cfg)
	addr := r.ready(t, "pg", port, "tcp")

	uid.Store(4242)
	assert.Empty(t, roundTrip(t, addr, "ping"))
	require.Eventually(t, func() bool {
		return strings.Contains(r.stderr.String(), "pg: local connection refused: peer uid 4242\n")
	}, 5*time.Second, 5*time.Millisecond)
	assert.Zero(t, f.streams.Load(), "a refused connection opens no gateway session")

	uid.Store(int64(os.Getuid()))
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // test client
	echoPing(t, c, "ping")
	dialRefused(t, addr, "--once: the second connection is refused")
	echoPing(t, c, "pong") // the first one keeps working
}

// A client of an http port that sends nothing does not hold the end of Run.
func TestConnectSiteSilentClient(t *testing.T) {
	port := freePortNum(t)
	_, cfg := testSetup(t, siteInfo, strconv.Itoa(int(port))+":grafana")
	r := startRun(t, cfg)
	c, err := net.Dial("tcp", r.siteReady(t, "grafana", port))
	require.NoError(t, err)
	defer c.Close()                   //nolint:errcheck // test client
	time.Sleep(50 * time.Millisecond) // the connection waits in the token check
	assert.NoError(t, r.stop(t), "Run returns within 1s of the cancel")
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = c.Read(make([]byte, 1))
	assert.Error(t, err, "the connection is closed")
	assert.NotContains(t, r.stderr.String(), "refused", "a silent client is not reported")
}
