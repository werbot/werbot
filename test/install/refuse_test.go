//go:build install

package install

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const ownUnit = "/etc/systemd/system/werbot-gateway.service"

// TestInstallRefusedBeforeChange: each of these refusals ends with 1 and its text before anything on the
// machine changes (the names under /etc, /usr, /var, /root and /opt stay the same): no key in the script and
// no --repo-key, a key file that is no key or does not exist, and a unit of the user that would replace the
// unit of the package. The unit stays as it is; after it is moved away the same call installs (control).
func TestInstallRefusedBeforeChange(t *testing.T) {
	t.Parallel()
	s := needStand(t)
	p := s.newPool(t, "refused")
	m := s.newMachine(t, debian, "refused")
	m.sh(`echo "mine" > /srv/notakey.asc`)

	// without --repo-key the key of the server decides: it has none until the owner commits deploy/pkg/werbot.asc
	// (refusal before any change); with one it is not the key that signed the test repository
	script := string(s.script(t))
	keyless := strings.Contains(script, "\nWERBOT_KEY=''\n")
	require.True(t, keyless || strings.Contains(script, "\nWERBOT_KEY='-----BEGIN PGP PUBLIC KEY BLOCK-----"), "the script carries no key or a PGP block, nothing else")
	t.Logf("the served script has a key: %v", !keyless)
	if keyless {
		m.requireRefused(s, p, "no key", "this server was built without the key of the package repository", "--repo", repoURL)
	} else {
		out, code, _ := m.installRaw(s, "--token", p.token, "--repo", repoURL)
		assert.Equal(t, 1, code, out)
		assert.Contains(t, out, "cannot install werbot from "+repoURL)
		assert.Regexp(t, "(?i)not signed|signature", out, "the key of the server did not sign the test repository")
		m.requireNotInstalled(debian)
	}
	// the checks of the key files come after the one of the unit, so the unit is not there yet
	for _, c := range []struct {
		name, text string
		args       []string
	}{
		{"not a key", "/srv/notakey.asc holds no public key in ASCII armor", []string{"--repo", repoURL, "--repo-key", "/srv/notakey.asc"}},
		{"no file", "cannot read /srv/missing.asc", []string{"--repo", repoURL, "--repo-key", "/srv/missing.asc"}},
	} {
		m.requireRefused(s, p, c.name, c.text, c.args...)
	}
	m.sh(`printf '[Service]\nExecStart=/bin/true\n' > ` + ownUnit)
	unit := m.sh("sha256sum " + ownUnit)
	m.requireRefused(s, p, "own unit", ownUnit+" replaces the unit of the package", "--repo", repoURL, "--repo-key", repoKey)
	assert.Equal(t, unit, m.sh("sha256sum "+ownUnit), "the unit of the user is untouched")
	assert.Zero(t, s.tokenUses(t, p.id, p.tokenID), "no token was spent")

	m.sh("rm " + ownUnit)
	out, code, _ := m.install(s, "--token", p.token)
	require.Zero(t, code, "the same call installs once the unit is moved away: %s", out)
	_, code = m.run("dpkg -s werbot")
	assert.Zero(t, code)
}

// requireRefused runs the script with --token and args and requires exit 1, text and an unchanged machine.
func (m *machine) requireRefused(s *stand, p pool, name, text string, args ...string) {
	m.t.Helper()
	before := m.fsum()
	out, code, _ := m.installRaw(s, append([]string{"--token", p.token}, args...)...)
	assert.Equal(m.t, 1, code, "%s: %s", name, out)
	assert.Contains(m.t, out, text, name)
	assert.Equal(m.t, before, m.fsum(), "%s changed the machine", name)
}

// TestInstallNoTunnel: exit 0 means a live tunnel. A gateway that is enrolled but cannot reach the tunnel port
// of the server ends the script with 1 and the address to check; the unit keeps trying and needs no new
// token. Once the way is open, the same call ends with 0.
func TestInstallNoTunnel(t *testing.T) {
	t.Parallel()
	s := needStand(t)
	p := s.newPool(t, "no-tunnel")
	m := s.newMachine(t, debian, "no-tunnel")
	out, code, _ := m.install(s, "--token", p.token)
	require.Zero(t, code, out)
	version := m.version()
	s.waitOnline(t, p.id, "no-tunnel", version)

	m.sh(`pkill -f '[T]CP-LISTEN:8443'`) // the way to the tunnel port of the server
	next, _ := s.newToken(t, p.id)
	out, code, _ = m.install(s, "--token", next)
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "the gateway is enrolled but has no connection to the server: check that this machine reaches https://127.0.0.1:8443")
	assert.Contains(t, out, "The service keeps trying and needs no new token")
	assert.Equal(t, "active", m.out("systemctl is-active werbot-gateway"), "the unit stays on")
	m.requireEnvWithoutToken(next)

	m.start("socat TCP-LISTEN:8443,bind=127.0.0.1,fork,reuseaddr TCP:server:8443")
	out, code, _ = m.install(s, "--token", next)
	require.Zero(t, code, "with the way open the same call ends well: %s", out)
	s.waitOnline(t, p.id, "no-tunnel", version)
}

// TestInstallTakenPort: on an enrolled gateway a run whose --ssh-addr is taken ends with 1 and the port text,
// without a request for a new token; the gateway is online again with the settings it had before; the next
// plain run ends 0.
func TestInstallTakenPort(t *testing.T) {
	t.Parallel()
	s := needStand(t)
	p := s.newPool(t, "taken-port")
	m := s.newMachine(t, debian, "taken-port")
	out, code, _ := m.install(s, "--token", p.token)
	require.Zero(t, code, out)
	version := m.version()
	s.waitOnline(t, p.id, "taken-port", version)
	before := m.sh("cat " + envFile)

	m.start("socat TCP-LISTEN:2022,reuseaddr,fork EXEC:true") // the port of the next run is taken
	next, _ := s.newToken(t, p.id)
	out, code, _ = m.install(s, "--token", next, "--ssh-addr", ":2022")
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "gateway did not start; see journalctl -u werbot-gateway")
	assert.Contains(t, out, "its SSH port is taken")
	assert.Contains(t, out, "the gateway starts again with the settings it had before: check "+s.url()+"/gateways")
	assert.NotContains(t, out, "create a new token")
	assert.Equal(t, before, m.sh("cat "+envFile), "the settings of the earlier run are back")
	assert.Equal(t, "600 root root", m.out(`stat -c '%a %U %G' `+envFile))
	s.waitOnline(t, p.id, "taken-port", version)
	assert.Equal(t, "active", m.out("systemctl is-active werbot-gateway"))

	out, code, _ = m.install(s, "--token", next)
	require.Zero(t, code, "the next plain run ends well: %s", out)
	m.requireEnvWithoutToken(next)
}
