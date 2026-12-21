package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

var testServer = sshServer{url: "https://werbot.example.com", host: "werbot.example.com"}

func TestSSHArgs(t *testing.T) {
	dir, exe := filepath.Join("home", "srv"), "/usr/local/bin/werbot"
	r := &werbotv1.AccessibleResource{Name: "db", SshAddress: "gw.example.com:2222"}
	got, err := sshArgs(dir, exe, testServer, r, "alice", []string{"uptime", "-a"})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"-i", filepath.Join(dir, "id_ed25519"),
		"-o", "CertificateFile=" + filepath.Join(dir, "id_ed25519-cert.pub"),
		"-o", "UserKnownHostsFile=" + filepath.Join(dir, "known_hosts"),
		"-o", "StrictHostKeyChecking=yes",
		"-o", "IdentitiesOnly=yes",
		"-o", "ProxyCommand=/usr/local/bin/werbot proxy --server https://werbot.example.com db",
		"-o", "HostKeyAlias=[gw.example.com]:2222",
		"alice+db@db.werbot.example.com", "uptime", "-a",
	}, got)

	got, err = sshArgs(dir, exe, testServer, &werbotv1.AccessibleResource{Name: "db", SshAddress: "[2001:db8::1]:22"}, "alice", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"HostKeyAlias=2001:db8::1", "alice+db@db.werbot.example.com"}, got[len(got)-2:])

	_, err = sshArgs(dir, exe, testServer, &werbotv1.AccessibleResource{Name: "db"}, "alice", nil)
	assert.EqualError(t, err, "gateway address for db is not set; ask an admin to set it on the Gateways page")
}

func TestKnownHostsLines(t *testing.T) {
	key, other := newPub(t), newPub(t)
	line := func(k ssh.PublicKey) string { return string(ssh.MarshalAuthorizedKey(k)) }
	rs := []*werbotv1.AccessibleResource{
		{Name: "a", SshAddress: "gw.example.com:2222", HostKey: line(key)},
		{Name: "b", SshAddress: "gw.example.com:2222", HostKey: line(key)},
		{Name: "c", SshAddress: "plain.example.com:22", HostKey: line(other)},
		{Name: "d", SshAddress: "nokey.example.com:2222"},
	}
	path := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, writeKnownHosts(path, rs))
	require.NoError(t, writeKnownHosts(path, rs))
	raw, err := os.ReadFile(path) //nolint:gosec // test temp file
	require.NoError(t, err)
	want := "[gw.example.com]:2222 " + line(key) + "plain.example.com " + line(other)
	assert.Equal(t, want, string(raw))
}

func TestSSHConfig(t *testing.T) {
	rs := []*werbotv1.AccessibleResource{
		{Name: "db", Kinds: []string{"terminal", "exec", "stream"}, SshAddress: "gw.example.com:2222"},
		{Name: "metrics", Kinds: []string{"datagram"}, SshAddress: "gw.example.com:2222"},
		{Name: "lost", Kinds: []string{"terminal"}},
	}
	got := sshConfig(filepath.Join("home", "srv"), sshServer{"http://target.localhost:8080", "target.localhost", "8080"}, "alice", rs)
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
	assert.Contains(t, string(raw), "[gw.example.com]:2222 ssh-ed25519 ")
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
	assert.Contains(t, string(got), "-o HostKeyAlias=[gw.example.com]:2222 -p "+h.srv.URL[strings.LastIndex(h.srv.URL, ":")+1:]+" alice+db@db.127.0.0.1 uptime -a")
	_, serr := os.Stat(filepath.Join(h.dir, "known_hosts"))
	assert.NoError(t, serr)
}

const wsGateway = "wss://gw.example.com/v1/ssh"

const relayGateway = "wss://werbot.example.com/v1/ssh/7c1f1bb0-5a0f-4a55-9d3a-0a2f3c4d5e6f"

// Every resource is reached through werbot proxy. The host key alias is the
// pool's address as known_hosts has it, also when the relay is on: a config
// printed earlier keeps finding its key.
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
	aliases := []string{"[gw.example.com]:2222", "plain.example.com", "[gw.example.com]:443", relay}
	got := sshConfig("dir", testServer, "alice", rs)
	var known strings.Builder
	for i, alias := range aliases {
		name := rs[i].GetName()
		assert.Contains(t, got, "Host "+name+".werbot.example.com\n  HostName "+name+".werbot.example.com\n  HostKeyAlias "+alias+"\n  ProxyCommand werbot proxy --server https://werbot.example.com "+name+"\n  User alice+"+name+"\n")
		if alias != relay {
			alias += "," + relay // for a config printed before the pool got the address
		}
		known.WriteString(alias + " " + line)
	}
	assert.Equal(t, len(aliases), strings.Count(got, "ProxyCommand"))
	assert.NotContains(t, got, "  Port ")
	assert.Contains(t, got, "# lost: gateway address is not set\n")

	path := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, writeKnownHosts(path, rs))
	raw, err := os.ReadFile(path) //nolint:gosec // test temp file
	require.NoError(t, err)
	assert.Equal(t, known.String(), string(raw))
}

func TestSSHArgsWebSocketOnly(t *testing.T) {
	exe := filepath.Join("opt", "werbot")
	got, err := sshArgs("dir", exe, testServer, &werbotv1.AccessibleResource{Name: "pg", WsUrl: wsGateway}, "alice", []string{"id"})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"-o", "ProxyCommand=" + resourceProxy(exe, testServer.url, "pg", runtime.GOOS),
		"-o", "HostKeyAlias=[gw.example.com]:443",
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
	require.NoError(t, writeKnownHosts(path, rs))
	raw, err := os.ReadFile(path) //nolint:gosec // test temp file
	require.NoError(t, err)
	assert.Equal(t, "[gw.example.com]:443 "+line+"[lab.example.com]:8088 "+line, string(raw))
}
