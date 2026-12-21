//go:build install

package install

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const unusedToken = "this gateway was enrolled already: it did not use the join token"

// enrolled puts a machine of debian called host into a new pool of s: it has installed and is online.
func (s *stand) enrolled(t *testing.T, host string) (*machine, pool, string) {
	t.Helper()
	p := s.newPool(t, host)
	m := s.newMachine(t, debian, host)
	out, code, _ := m.install(s, "--token", p.token)
	require.Zero(t, code, out)
	version := m.version()
	s.waitOnline(t, p.id, host, version)
	return m, p, version
}

// TestInstallOtherServer: a gateway that belongs to one server and gets the script and a token of another
// ends with 1 and says which server it belongs to, before any change: gateway.env is the same, the unit's
// process is the same, the instance stays online at the first server, the second server has no instance and
// its token is unspent. After gateway.json is removed the same call ends with 0 and the instance is online
// at the second server.
func TestInstallOtherServer(t *testing.T) {
	t.Parallel()
	s := needStand(t)
	o := s.otherServer(t)
	m, p, version := s.enrolled(t, "move-server")
	q := o.newPool(t, "moved")
	m.reach(o)
	env, pid := m.sh("cat "+envFile), m.mainPID()

	out, code, _ := m.install(o, "--token", q.token)
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "this gateway belongs to another Werbot server (https://127.0.0.1:8443): to move it here, remove "+gatewayState+" and run again")
	assert.Equal(t, env, m.sh("cat "+envFile), "gateway.env is as it was")
	assert.Equal(t, pid, m.mainPID(), "the gateway did not restart")
	s.waitOnline(t, p.id, "move-server", version)
	assert.Empty(t, o.pool(t, q.id).GetInstances(), "the second server has no instance")
	assert.Zero(t, o.tokenUses(t, q.id, q.tokenID), "the token of the second server is unspent")

	m.sh("rm " + gatewayState)
	out, code, _ = m.install(o, "--token", q.token)
	require.Zero(t, code, "after the identity is removed the same call moves the gateway: %s", out)
	o.waitOnline(t, q.id, "move-server", version)
	assert.EqualValues(t, 1, o.tokenUses(t, q.id, q.tokenID), "the token of the second server is spent")
	m.requireEnvOf(o, q.token)
}

// TestInstallNewAddress: the script of the same server with another address (the same server under another
// name) and a new token ends with 0 on an enrolled gateway: it did not use the token, gateway.env names the
// new address, the pool has still one instance and it is online (the tunnel address stays the one of the
// identity).
func TestInstallNewAddress(t *testing.T) {
	t.Parallel()
	s := needStand(t)
	m, p, version := s.enrolled(t, "new-address")
	next, nextID := s.newToken(t, p.id)
	renamed := "http://localhost:" + s.port

	out, code, _ := m.installVia(s, `sed "s|^WERBOT_URL='[^']*'|WERBOT_URL='`+renamed+`'|"`, "--token", next, "--repo", repoURL, "--repo-key", repoKey)
	require.Zero(t, code, out)
	assert.Contains(t, out, unusedToken)
	env := m.sh("cat " + envFile)
	assert.Contains(t, env, "WERBOT_GATEWAY_SERVER_URL="+renamed)
	assert.Equal(t, 1, strings.Count(env, "WERBOT_GATEWAY_SERVER_URL="), "gateway.env names the address once")
	s.waitOnline(t, p.id, "new-address", version)
	assert.Len(t, s.pool(t, p.id).GetInstances(), 1, "the new address adds no instance")
	assert.Zero(t, s.tokenUses(t, p.id, nextID), "the new token stays unspent")
	m.requireNoTokenInEnv(next)
}

// TestInstallOtherPool: an enrolled gateway and a token of another pool of the same server end with 0 and
// the text that the token was not used: the instance stays in its pool, the other pool has none and its
// token is unspent.
func TestInstallOtherPool(t *testing.T) {
	t.Parallel()
	s := needStand(t)
	m, p, version := s.enrolled(t, "other-pool")
	q := s.newPool(t, "other-pool-2")

	out, code, _ := m.install(s, "--token", q.token)
	require.Zero(t, code, out)
	assert.Contains(t, out, unusedToken)
	s.waitOnline(t, p.id, "other-pool", version)
	assert.Empty(t, s.pool(t, q.id).GetInstances(), "the other pool has no instance")
	assert.Zero(t, s.tokenUses(t, q.id, q.tokenID), "the token of the other pool is unspent")
	m.requireEnvWithoutToken(q.token)
}
