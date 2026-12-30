package cli

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
)

// sshTarget is what OpenSSH reads from args: the keys of a shared connection,
// and the options that find the gateway.
func sshTarget(t *testing.T, args ...string) (shared string, options map[string]string) {
	t.Helper()
	out, err := exec.Command("ssh", append([]string{"-G"}, args...)...).CombinedOutput() //nolint:gosec // test arguments
	require.NoError(t, err, "%s", out)
	options = map[string]string{}
	for line := range strings.Lines(string(out)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		options[k] = v
	}
	return options["user"] + "@" + options["hostname"] + ":" + options["port"], options
}

// OpenSSH shares a connection (ControlPath) between equal hosts, ports and
// users without a new host key check: a resource of one name and login on two
// servers must never be the same, by the config or by werbot ssh. The name of
// its host key differs too. The servers here differ in the host or only in the
// port.
func TestServersShareNoConnection(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh is not in PATH")
	}
	r := &werbotv1.AccessibleResource{Name: "db", Kinds: []string{"terminal"}, RelayUrl: relayGateway}
	seen := map[string]string{}
	for _, server := range []string{"https://staging.example.com", "https://prod.example.com", "https://prod.example.com:8443", "http://localhost:8080", "http://localhost:8090", "http://[::1]:8080"} {
		srv, err := newSSHServer(server)
		require.NoError(t, err)
		cfg := filepath.Join(t.TempDir(), "config")
		require.NoError(t, os.WriteFile(cfg, []byte(sshConfig("dir", srv, profileOn(server), []*werbotv1.AccessibleResource{r})), 0o600))
		shared, block := sshTarget(t, "-F", cfg, "db."+srv.host)
		alias := block["hostkeyalias"]
		for _, name := range []string{shared, alias} {
			assert.Empty(t, seen[name], "%s and %s: %s", server, seen[name], name)
			seen[name] = server
		}
		assert.Equal(t, resourceProxy("werbot", profileOn(server), "db", runtime.GOOS), block["proxycommand"])

		argv, err := sshArgs("dir", "/usr/bin/werbot", srv, profileOn(server), r, nil)
		require.NoError(t, err)
		direct, options := sshTarget(t, append([]string{"-F", os.DevNull}, argv...)...)
		assert.Equal(t, shared, direct, "werbot ssh and the block of one server are one destination")
		assert.Equal(t, resourceProxy("/usr/bin/werbot", profileOn(server), "db", runtime.GOOS), options["proxycommand"])
		assert.Equal(t, alias, options["hostkeyalias"])
	}
	assert.Len(t, seen, 12)
}

// The server reaches werbot as one argument, whatever the shell; a plain URL
// needs no quotes.
func TestResourceProxyQuoted(t *testing.T) {
	assert.Equal(t, "werbot proxy --server https://h.example.com:8443 --org "+testOrg+" db", resourceProxy("werbot", profileOn("https://h.example.com:8443"), "db", "linux"))
	assert.Equal(t, `'/opt/my tools/50%%werbot' proxy --server 'http://[::1]:8080' --org `+testOrg+" db", resourceProxy("/opt/my tools/50%werbot", profileOn("http://[::1]:8080"), "db", "linux"))
	assert.Equal(t, `"C:\My Tools\werbot.exe" proxy --server https://h --org `+testOrg+" db", resourceProxy(`C:\My Tools\werbot.exe`, profileOn("https://h"), "db", "windows"))
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell")
	}
	exe := filepath.Join(t.TempDir(), "my tools", "50%werbot")
	const server = "https://a;b&c$d'e"
	assert.Equal(t, []string{"proxy", "--server", server, "--org", testOrg, "db"}, runProxyCommand(t, exe, resourceProxy(exe, profileOn(server), "db", runtime.GOOS)))
}

// werbot proxy --server uses the profile of that server while another one is
// the current; without it the last login or WERBOT_SERVER counts.
func TestProxyServer(t *testing.T) {
	a, b := newHarness(t), newHarness(t)
	_, seenA := onlyRelay(t, a)
	_, seenB := onlyRelay(t, b)
	a.vars["WERBOT_HOME"] = b.home // one home with both profiles
	require.NoError(t, os.CopyFS(filepath.Join(b.home, filepath.Base(a.dir)), os.DirFS(a.dir)))
	proxy := func(args ...string) {
		t.Helper()
		b.env.Stdin = strings.NewReader("ping")
		b.out.Reset()
		require.NoError(t, b.run(append([]string{"proxy"}, args...)...))
		assert.Equal(t, "ping", b.out.String())
	}
	proxy("db") // B is the last login
	assert.Len(t, seenB(), 1)
	assert.Empty(t, seenA())
	proxy("--server", a.srv.URL, "db")
	assert.Len(t, seenB(), 1)
	assert.Len(t, seenA(), 1)
	b.vars["WERBOT_SERVER"] = a.srv.URL
	proxy("db")
	assert.Len(t, seenA(), 2)
	proxy("--server", b.srv.URL, "db") // the flag wins
	assert.Len(t, seenB(), 2)

	assert.EqualError(t, b.run("proxy", "--server", "https://other.example.test", "db"),
		"not logged in to https://other.example.test; run werbot login --server https://other.example.test")
	assert.ErrorContains(t, b.run("proxy", "--server", "other", "db"), "invalid server URL")

	agent := &clientauth.Profile{Server: "http://127.0.0.1:1", Login: "alice", UserID: uuid.New(), OrgID: uuid.New(), AccessToken: "t",
		AccessExpiry: time.Now().Add(time.Hour), Agent: "bot"}
	require.NoError(t, agent.Save(b.home))
	assert.ErrorIs(t, b.run("proxy", "--server", agent.Server, "db"), clientauth.ErrAgentProfile)
}

// werbot proxy --org refuses a profile of another organization, or of none,
// before it asks the server or dials: the refusal needs no server at all. What
// follows is what the user reads under a block printed before a switch.
func TestProxyOrg(t *testing.T) {
	h := newHarness(t)
	_, seen := onlyRelay(t, h)
	_, p, err := loadProfile(h.env)
	require.NoError(t, err)
	own := p.OrgID.String()
	for _, org := range []string{own, strings.ToUpper(own)} { // control
		h.env.Stdin = strings.NewReader("ping")
		h.out.Reset()
		require.NoError(t, h.run("proxy", "--server", h.srv.URL, "--org", org, "db"))
		assert.Equal(t, "ping", h.out.String())
	}
	require.Len(t, seen(), 2)
	require.EqualError(t, h.run("proxy", "--org", own, "ws://127.0.0.1:1"), "resource ws://127.0.0.1:1 not found or not accessible")

	h.srv.Close()
	for _, now := range []uuid.UUID{uuid.New(), uuid.Nil} {
		p.OrgID = now
		require.NoError(t, p.Save(h.home))
		for _, args := range [][]string{{"--server", h.srv.URL, "--org", own, "db"}, {"--org", own, "db"}, {"--org", own, "ws://127.0.0.1:1"}} {
			assert.EqualError(t, h.run(append([]string{"proxy"}, args...)...),
				"this connection belongs to organization "+own+" of "+h.srv.URL+", and werbot is signed in to organization "+now.String()+
					"; run werbot login --server "+h.srv.URL+" --org "+own+", or replace the ssh config with what werbot ssh-config prints now")
		}
	}
	assert.Len(t, seen(), 2)
}

// With --server the argument is always a resource: an unknown one, a host or a
// URL is not dialed. Without it the argument may still be a host[:port].
func TestProxyServerTakesResourcesOnly(t *testing.T) {
	h := newHarness(t)
	_, seen := onlyRelay(t, h)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	var dialed atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			dialed.Add(1)
			_, _ = c.Write([]byte("gateway"))
			_ = c.Close()
		}
	}()
	host := ln.Addr().String()
	require.NoError(t, h.run("proxy", host)) // control: the form without --server
	assert.Equal(t, "gateway", h.out.String())
	require.EqualValues(t, 1, dialed.Load())

	for _, arg := range []string{"gone", host, "ws://" + host} {
		assert.EqualError(t, h.run("proxy", "--server", h.srv.URL, arg), "resource "+arg+" not found or not accessible")
	}
	assert.EqualValues(t, 1, dialed.Load())
	assert.Empty(t, seen())
}
