package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/mcpserver"
)

// otherHostKey replaces the host key of every line of p's known_hosts and
// keeps the names.
func otherHostKey(t *testing.T, home string, p *clientauth.Profile) {
	t.Helper()
	path := filepath.Join(clientauth.Dir(home, p.Server), "known_hosts")
	raw, err := os.ReadFile(path) //nolint:gosec // test temp dir
	require.NoError(t, err)
	_, names, _, _, rest, err := gossh.ParseKnownHosts(raw)
	require.NoError(t, err)
	require.Empty(t, rest, "one pool, one line")
	require.NoError(t, clientauth.WriteFile(path, []byte(knownhosts.Line(names, newSigner(t).PublicKey())+"\n")))
}

// The commands of werbot work with a pool that has the relay alone: OpenSSH
// through ssh-config, werbot ssh and ssh_exec of werbot mcp. All of them,
// the agent's too, count for alice in the rate limit of the relay. When the
// pool gets an address, the config printed before keeps working.
func TestE2ERelayOnlyPool(t *testing.T) {
	s := startStack(t)
	s.addResource(t, "srv", "ssh")
	home, p := s.cliLogin(t, false)
	s.certReady(t, home, p) // straight to the gateway: the pool has a snapshot with the resource

	assert.Equal(t, "Linux\n", s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"}).exec(t, "uname").Stdout)
	before := s.openSSHWorks(t, home)
	assert.Equal(t, 3, s.count(t, "SELECT count(*) FROM session WHERE command IN ('uname', 'echo hi') AND transport = 'relay'"))
	assert.Equal(t, 3, s.count(t, "SELECT sum(count) FROM rate_limit WHERE key = 'relay:127.0.0.1:' || $1", s.alice))
	assert.Equal(t, 1, s.count(t, "SELECT count(DISTINCT key) FROM rate_limit WHERE key LIKE 'relay:%'"))

	s.setSSHAddress(t)
	after := s.openSSHWorks(t, home)
	require.NotEqual(t, before.config, after.config, "the pool has a new name in known_hosts")
	out, err := before.run(t)
	require.NoError(t, err, out)
	assert.Equal(t, "hi\n", out)

	otherHostKey(t, home, p)
	for name, c := range map[string]openSSH{"relay name": before, "address": after} {
		out, err := c.run(t)
		require.Error(t, err, name)
		assert.Contains(t, out, "Host key verification failed", name)
	}
}
