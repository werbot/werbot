package app

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/mcpserver"
)

// knownNames are the names of the one line of p's known_hosts: one resource.
func knownNames(t *testing.T, home string, p *clientauth.Profile) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(clientauth.Dir(home, p.Server), "known_hosts"))
	require.NoError(t, err)
	_, names, _, _, rest, err := gossh.ParseKnownHosts(raw)
	require.NoError(t, err)
	require.Empty(t, rest, "one resource, one line")
	return names
}

var aliasLine = regexp.MustCompile(`HostKeyAlias .*`)

// checking is o with alias as the name of the host key.
func (o openSSH) checking(alias string) openSSH {
	return openSSH{config: aliasLine.ReplaceAllLiteralString(o.config, "HostKeyAlias "+alias), dest: o.dest}
}

// config12 is the block of srv that werbot 1.2 printed for a pool at address:
// ssh dials it and checks the host key under it.
func config12(t *testing.T, home string, p *clientauth.Profile, address string) openSSH {
	t.Helper()
	host, port, err := net.SplitHostPort(address)
	require.NoError(t, err)
	return openSSH{dest: "srv.werbot", config: fmt.Sprintf("Host srv.werbot\n  HostName %s\n  Port %s\n  User alice+srv\n  IdentityFile %[3]s/id_ed25519\n"+
		"  CertificateFile %[3]s/id_ed25519-cert.pub\n  UserKnownHostsFile %[3]s/known_hosts\n  IdentitiesOnly yes\n", host, port, clientauth.Dir(home, p.Server))}
}

// The commands of werbot work with a pool that has the relay alone: OpenSSH
// through ssh-config, werbot ssh and ssh_exec of werbot mcp. All of them,
// the agent's too, count for alice in the rate limit of the relay.
func TestE2ERelayOnlyPool(t *testing.T) {
	s := startStack(t)
	s.addResource(t, "srv", "ssh")
	home, p := s.cliLogin(t, false)
	s.certReady(t, home, p) // straight to the gateway: the pool has a snapshot with the resource

	assert.Equal(t, "Linux\n", s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"}).exec(t, "uname").Stdout)
	s.openSSHWorks(t, home)
	assert.Equal(t, 3, s.count(t, "SELECT count(*) FROM session WHERE command IN ('uname', 'echo hi') AND transport = 'relay'"))
	assert.Equal(t, 3, s.count(t, "SELECT sum(count) FROM rate_limit WHERE key = 'relay:127.0.0.1:' || $1", s.alice))
	assert.Equal(t, 1, s.count(t, "SELECT count(DISTINCT key) FROM rate_limit WHERE key LIKE 'relay:%'"))
}

// unchecked is o without --org for werbot proxy, which then leaves known_hosts
// as it is.
func (o openSSH) unchecked() openSSH {
	return openSSH{config: orgFlag.ReplaceAllLiteralString(o.config, ""), dest: o.dest}
}

var orgFlag = regexp.MustCompile(` --org \S+`)

// A config printed once keeps working while the addresses of the pool change,
// and no other command has to write known_hosts: its own proxy does. In every
// state the names there are the address of the pool and the resource, and
// another host key is refused under both.
func TestE2ERelayOnlyPoolGetsAddress(t *testing.T) {
	s := startStack(t)
	s.addResource(t, "srv", "ssh")
	home, p := s.cliLogin(t, false)
	s.certReady(t, home, p)
	printed := s.openSSHWorks(t, home)
	known := filepath.Join(clientauth.Dir(home, p.Server), "known_hosts")
	setAddress := func(address string, relay bool) {
		t.Helper()
		_, err := s.api.gws.UpdateGateway(t.Context(), connect.NewRequest(&werbotv1.UpdateGatewayRequest{
			Id: s.gatewayID.String(), SshAddress: address, Relay: proto.Bool(relay)}))
		require.NoError(t, err)
	}
	works := func(name string, c openSSH) {
		t.Helper()
		out, err := c.run(t)
		require.NoError(t, err, "%s: %s", name, out)
		assert.Equal(t, "hi\n", out, name)
	}
	refused := func(name string, c openSSH) {
		t.Helper()
		out, err := c.run(t)
		require.Error(t, err, name)
		assert.Contains(t, out, "Host key verification failed", name)
	}

	relayName := "werbot-relay-" + s.gatewayID.String()
	for _, state := range []struct {
		name, address string
		relay         bool
		known         string // the name of the pool by its address
	}{
		{"relay alone", "", true, relayName},
		{"address added", s.gwSSH, true, knownhosts.Normalize(s.gwSSH)},
		{"relay turned off", s.gwSSH, false, knownhosts.Normalize(s.gwSSH)},
		{"address removed, relay on", "", true, relayName},
	} {
		t.Run(state.name, func(t *testing.T) {
			setAddress(state.address, state.relay)
			works("printed", printed)
			names := knownNames(t, home, p)
			require.Len(t, names, 2)
			require.Equal(t, state.known, names[0])
			require.Contains(t, printed.config, "  HostKeyAlias "+names[1]+"\n")

			configs := map[string]openSSH{"resource name": printed.unchecked(), "address name": printed.unchecked().checking(names[0])}
			if state.address != "" {
				configs["werbot 1.2"] = config12(t, home, p, state.address)
			}
			for name, c := range configs {
				works(name, c)
			}
			other := newSigner(t).PublicKey()
			require.NoError(t, clientauth.WriteFile(known, []byte("# organization "+p.OrgID.String()+"\n"+knownhosts.Line(names, other)+"\n")))
			for name, c := range configs {
				refused(name, c)
			}
			out, err := printed.run(t)
			require.NoError(t, err, out)
			assert.Contains(t, out, "werbot: the gateway key of srv changed: "+gossh.FingerprintSHA256(other)+" before, SHA256:")
			works("printed, said once", printed)
			assert.Equal(t, printed, s.openSSHWorks(t, home), "a new print is the same")
		})
	}

	acceptNew := openSSH{config: "Host *\n  StrictHostKeyChecking accept-new\n" + printed.config, dest: printed.dest}
	require.NoError(t, os.Remove(known))
	works("accept-new above, no known_hosts", acceptNew)
	assert.Equal(t, relayName, knownNames(t, home, p)[0], "written by the proxy, not learned by ssh")
	setAddress(s.target.Addr, true) // an SSH server with another host key
	refused("printed", printed)
	refused("accept-new above", acceptNew)
}

// Many ssh of one printed config run at once while the list of resources
// changes: every one finds a whole known_hosts.
func TestE2EManySSHShareKnownHosts(t *testing.T) {
	s := startStack(t)
	s.addResource(t, "srv", "ssh")
	home, p := s.cliLogin(t, false)
	s.certReady(t, home, p)
	printed := s.openSSHWorks(t, home)
	dir, cfg := clientauth.Dir(home, p.Server), filepath.Join(t.TempDir(), "ssh_config")
	require.NoError(t, os.WriteFile(cfg, []byte(printed.config), 0o600))
	require.NoError(t, os.Remove(filepath.Join(dir, "known_hosts"))) // every run needs the file of a proxy
	s.addResource(t, "srv2", "ssh")

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			out, err := exec.CommandContext(t.Context(), "ssh", "-F", cfg, "-o", "BatchMode=yes", printed.dest, "echo", "hi").CombinedOutput() //nolint:gosec // test temp config and loopback host
			assert.NoError(t, err, "%s", out)
			assert.Equal(t, "hi\n", string(out))
		})
	}
	for _, name := range []string{"srv3", "srv4", "srv5"} {
		s.addResource(t, name, "ssh")
	}
	wg.Wait()
	out, err := printed.run(t)
	require.NoError(t, err, out)
	raw, err := os.ReadFile(filepath.Join(dir, "known_hosts")) //nolint:gosec // test temp dir
	require.NoError(t, err)
	assert.Equal(t, 5, strings.Count(string(raw), "werbot-resource-"))
	left, err := filepath.Glob(filepath.Join(dir, ".tmp-*"))
	require.NoError(t, err)
	assert.Empty(t, left)
}
