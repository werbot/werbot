package cli

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
)

var testServer = sshServer{host: "werbot.example.com"}

const testOrg = "7c1f1bb0-5a0f-4a55-9d3a-0a2f3c4d5e6f"

// profileOn is alice's profile on server in testOrg.
func profileOn(server string) *clientauth.Profile {
	return &clientauth.Profile{Server: server, Login: "alice", OrgID: uuid.MustParse(testOrg)}
}

// testHeader is the first line of known_hosts for testOrg.
const testHeader = "# organization " + testOrg + "\n"

var testProfile = profileOn("https://werbot.example.com")

func TestSSHArgs(t *testing.T) {
	dir, exe := filepath.Join("home", "srv"), "/usr/local/bin/werbot"
	r := &werbotv1.AccessibleResource{Name: "db", SshAddress: "gw.example.com:2222"}
	got, err := sshArgs(dir, exe, testServer, testProfile, r, []string{"uptime", "-a"})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"-i", filepath.Join(dir, "id_ed25519"),
		"-o", "CertificateFile=" + filepath.Join(dir, "id_ed25519-cert.pub"),
		"-o", "UserKnownHostsFile=" + filepath.Join(dir, "known_hosts"),
		"-o", "StrictHostKeyChecking=yes",
		"-o", "IdentitiesOnly=yes",
		"-o", "ProxyCommand=/usr/local/bin/werbot proxy --server https://werbot.example.com --org " + testOrg + " db",
		"-o", "HostKeyAlias=werbot-resource-db.werbot.example.com",
		"alice+db@db.werbot.example.com", "uptime", "-a",
	}, got)

	_, err = sshArgs(dir, exe, testServer, testProfile, &werbotv1.AccessibleResource{Name: "db", Kinds: []string{"terminal"}}, nil)
	assert.EqualError(t, err, "gateway address for db is not set; ask an admin to set it on the Gateways page")
}

func TestKnownHostsLines(t *testing.T) {
	key, other := newPub(t), newPub(t)
	line := func(k ssh.PublicKey) string { return string(ssh.MarshalAuthorizedKey(k)) }
	rs := []*werbotv1.AccessibleResource{
		{Name: "a", SshAddress: "gw.example.com:2222", HostKey: line(key)},
		{Name: "b", SshAddress: "gw.example.com:2222", HostKey: line(key)},
		{Name: "c", SshAddress: "[2001:db8::1]:22", HostKey: line(other)},
		{Name: "d", SshAddress: "nokey.example.com:2222"},
	}
	path := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, writeKnownHosts(io.Discard, path, testProfile, rs))
	require.NoError(t, writeKnownHosts(io.Discard, path, testProfile, rs))
	raw, err := os.ReadFile(path) //nolint:gosec // test temp file
	require.NoError(t, err)
	want := testHeader + "[gw.example.com]:2222,werbot-resource-a.werbot.example.com " + line(key) +
		"[gw.example.com]:2222,werbot-resource-b.werbot.example.com " + line(key) +
		"2001:db8::1,werbot-resource-c.werbot.example.com " + line(other)
	assert.Equal(t, want, string(raw))
}

func TestSSHConfig(t *testing.T) {
	rs := []*werbotv1.AccessibleResource{
		{Name: "db", Kinds: []string{"terminal", "exec", "stream"}, SshAddress: "gw.example.com:2222"},
		{Name: "metrics", Kinds: []string{"datagram"}, SshAddress: "gw.example.com:2222"},
		{Name: "lost", Kinds: []string{"terminal"}},
	}
	got := sshConfig(filepath.Join("home", "srv"), sshServer{"target.localhost", "8080"}, profileOn("http://target.localhost:8080"), rs)
	want, err := os.ReadFile(filepath.Join("testdata", "ssh_config"))
	require.NoError(t, err)
	assert.Equal(t, strings.ReplaceAll(string(want), "home/srv/", filepath.Join("home", "srv")+string(filepath.Separator)), got)
}

func TestSSHConfigCommand(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.run("ssh-config"))
	assert.Contains(t, h.out.String(), "Host db.127.0.0.1\n")
	raw, err := os.ReadFile(filepath.Join(h.dir, "known_hosts"))
	require.NoError(t, err)
	assert.Contains(t, string(raw), "[gw.example.com]:2222,"+hostKeyName(h.srv.URL, "db")+" ssh-ed25519 ")
	assert.Contains(t, h.out.String(), "  HostKeyAlias "+hostKeyName(h.srv.URL, "db")+"\n")
}

// OpenSSH runs commands from the printed config: a resource whose name the server
// would not take is left out and named on stderr, the others are printed.
func TestSSHConfigRefusesUnsafeNames(t *testing.T) {
	h := newHarness(t)
	for _, name := range []string{"web\n  ProxyCommand other", "a b", "*", "", strings.Repeat("a", 64), "web\n"} {
		h.resources = append(h.resources, &werbotv1.AccessibleResource{Name: name, Allowed: true, Kinds: []string{"exec"},
			SshAddress: h.resources[0].GetSshAddress(), HostKey: h.resources[0].GetHostKey()})
	}
	h.resources = append(h.resources, &werbotv1.AccessibleResource{Name: "web\n  ProxyCommand other", Allowed: true, Kinds: []string{"exec"}},
		&werbotv1.AccessibleResource{Name: "-", Allowed: true, Kinds: []string{"exec"}, SshAddress: "gw:22", HostKey: h.resources[0].GetHostKey()})
	require.NoError(t, h.run("ssh-config"))
	out := h.out.String()
	assert.Equal(t, 2, strings.Count(out, "Host "), out)
	assert.Contains(t, out, "Host db.127.0.0.1\n")
	assert.Contains(t, out, "Host -.127.0.0.1\n", "a name the server takes")
	assert.NotContains(t, out, "ProxyCommand other")
	assert.Equal(t, 7, strings.Count(h.errOut.String(), "\n"), "one line each")
	assert.Contains(t, h.errOut.String(), `werbot: resource "web?  ProxyCommand other" is left out: its name does not match ^[a-z0-9-]{1,63}$`+"\n")
	raw, err := os.ReadFile(filepath.Join(h.dir, "known_hosts"))
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "ProxyCommand")
}

func TestSSHUnknownResource(t *testing.T) {
	h := newHarness(t)
	assert.EqualError(t, h.run("ssh", "nope"), "resource nope not found or not accessible")
}

// The exit code of ssh reaches the caller as an ExitCode() error.
func TestSSHExitCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	h := newHarness(t)
	bin := t.TempDir()
	argv := filepath.Join(bin, "argv")
	stub := "#!/bin/sh\necho \"$@\" > " + argv + "\nexit 3\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "ssh"), []byte(stub), 0o700)) //nolint:gosec // test stub
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := h.run("ssh", "db", "--", "uptime", "-a")
	ee, ok := errors.AsType[*exec.ExitError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, 3, ee.ExitCode())
	got, rerr := os.ReadFile(argv) //nolint:gosec // test temp file
	require.NoError(t, rerr)
	assert.Contains(t, string(got), "-o HostKeyAlias="+hostKeyName(h.srv.URL, "db")+" -p "+portOf(h.srv.URL)+" alice+db@db.127.0.0.1 uptime -a")
	_, serr := os.Stat(filepath.Join(h.dir, "known_hosts"))
	assert.NoError(t, serr)
}

const wsGateway = "wss://gw.example.com/v1/ssh"

const relayGateway = "wss://werbot.example.com/v1/ssh/7c1f1bb0-5a0f-4a55-9d3a-0a2f3c4d5e6f"

// Every resource is reached through werbot proxy. The host key alias has no
// address of the pool in it. known_hosts has the address first, for werbot
// connect and the configs of werbot 1.2, then the alias.
func TestSSHConfigProxyAll(t *testing.T) {
	key := newPub(t)
	line := string(ssh.MarshalAuthorizedKey(key))
	kinds := []string{"terminal"}
	rs := []*werbotv1.AccessibleResource{
		{Name: "db", Kinds: kinds, SshAddress: "gw.example.com:2222", WsUrl: wsGateway, RelayUrl: relayGateway, HostKey: line},
		{Name: "std", Kinds: kinds, SshAddress: "plain.example.com:22", RelayUrl: relayGateway, HostKey: line},
		{Name: "pg", Kinds: kinds, WsUrl: wsGateway, RelayUrl: relayGateway, HostKey: line},
		{Name: "lab", Kinds: kinds, RelayUrl: relayGateway, HostKey: line},
		{Name: "lost", Kinds: kinds, HostKey: line},
	}
	const relay = "werbot-relay-7c1f1bb0-5a0f-4a55-9d3a-0a2f3c4d5e6f"
	addresses := []string{"[gw.example.com]:2222", "plain.example.com", "[gw.example.com]:443", relay}
	got := sshConfig("dir", testServer, testProfile, rs)
	var known strings.Builder
	for i, address := range addresses {
		name := rs[i].GetName()
		alias := "werbot-resource-" + name + ".werbot.example.com"
		assert.Contains(t, got, "Host "+name+".werbot.example.com\n  HostName "+name+".werbot.example.com\n  HostKeyAlias "+alias+"\n  ProxyCommand werbot proxy --server https://werbot.example.com --org "+testOrg+" "+name+"\n  User alice+"+name+"\n")
		known.WriteString(address + "," + alias + " " + line)
	}
	assert.Equal(t, len(addresses), strings.Count(got, "ProxyCommand"))
	assert.NotContains(t, got, "  Port ")
	assert.Contains(t, got, "# lost: gateway address is not set\n")

	path := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, writeKnownHosts(io.Discard, path, testProfile, rs))
	raw, err := os.ReadFile(path) //nolint:gosec // test temp file
	require.NoError(t, err)
	assert.Equal(t, testHeader+known.String(), string(raw))
}

func TestSSHArgsWebSocketOnly(t *testing.T) {
	exe := filepath.Join("opt", "werbot")
	got, err := sshArgs("dir", exe, testServer, testProfile, &werbotv1.AccessibleResource{Name: "pg", WsUrl: wsGateway}, []string{"id"})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"-o", "ProxyCommand=" + resourceProxy(exe, testProfile, "pg", runtime.GOOS),
		"-o", "HostKeyAlias=werbot-resource-pg.werbot.example.com",
		"alice+pg@pg.werbot.example.com", "id",
	}, got[len(got)-6:])
	assert.NotContains(t, got, "-p")
}

func TestKnownHostsWebSocketAlias(t *testing.T) {
	key := newPub(t)
	line := string(ssh.MarshalAuthorizedKey(key))
	rs := []*werbotv1.AccessibleResource{
		{Name: "pg", WsUrl: wsGateway, HostKey: line},
		{Name: "lab", WsUrl: "ws://lab.example.com:8088", HostKey: line},
	}
	path := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, writeKnownHosts(io.Discard, path, testProfile, rs))
	raw, err := os.ReadFile(path) //nolint:gosec // test temp file
	require.NoError(t, err)
	assert.Equal(t, testHeader+"[gw.example.com]:443,werbot-resource-pg.werbot.example.com "+line+"[lab.example.com]:8088,werbot-resource-lab.werbot.example.com "+line, string(raw))
}
