//go:build install

package install

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

const (
	unitWait = 60 * time.Second // the gateway is active and online after the script
	envFile  = "/etc/werbot/gateway.env"
)

// leaked tells whether the token is in a file the machine keeps: the settings of the gateway, its state, the
// repository sources. The token never comes into the failure message.
func (m *machine) leaked(token string) bool {
	m.t.Helper()
	_, code := m.run(`dirs=/etc; [ ! -d /var/lib/werbot ] || dirs="$dirs /var/lib/werbot"; grep -rlF -- "$1" $dirs 2>/dev/null`, token)
	require.Contains(m.t, []int{0, 1}, code, "grep for the token failed")
	return code == 0
}

// requireNoTokenInEnv requires gateway.env to be 0600 root and the token to be in no file of the machine.
func (m *machine) requireNoTokenInEnv(token string) {
	m.t.Helper()
	assert.Equal(m.t, "600 root root", strings.TrimSpace(m.sh(`stat -c '%a %U %G' `+envFile)), "owner and mode of gateway.env")
	assert.NotContains(m.t, m.sh("cat "+envFile), "WERBOT_GATEWAY_JOIN_TOKEN", "gateway.env still names a join token")
	assert.False(m.t, m.leaked(token), "a file of the machine still holds the join token")
}

// requireEnvWithoutToken is requireNoTokenInEnv and gateway.env names the server of the stand: a run that
// ended with 0 wrote it.
func (m *machine) requireEnvWithoutToken(token string) { m.requireEnvOf(st, token) }

// requireEnvOf is requireEnvWithoutToken for the server s.
func (m *machine) requireEnvOf(s *stand, token string) {
	m.t.Helper()
	m.requireNoTokenInEnv(token)
	assert.Contains(m.t, m.sh("cat "+envFile), "WERBOT_GATEWAY_SERVER_URL="+s.url())
}

// TestInstallDebian: the script installs from the local repository, the service is active within 60 s, the
// instance is online with the version of werbot-server, gateway.env is 0600 root with no token. A second run
// with a new token ends with 0, adds no second instance and leaves the new token unspent.
func TestInstallDebian(t *testing.T) { testInstall(t, debian) }

// TestInstallUbuntu: as TestInstallDebian on Ubuntu 24.04.
func TestInstallUbuntu(t *testing.T) { testInstall(t, ubuntu) }

// TestInstallRocky: as TestInstallDebian through dnf; the package of the repository checks with rpm -K.
func TestInstallRocky(t *testing.T) { testInstall(t, rocky) }

func testInstall(t *testing.T, d distro) {
	t.Parallel()
	s := needStand(t)
	host := "m-" + d.name
	p := s.newPool(t, host)
	m := s.newMachine(t, d, host)

	m.requireCleanStdout()
	m.sh("rm -rf /root/.gnupg")                    // gpg then writes a notice of its own to stderr the first time
	m.sh("echo " + p.token + " > /etc/leak-probe") // control: a token in a file is found
	require.True(t, m.leaked(p.token), "the search for a leaked token finds one")
	m.sh("rm /etc/leak-probe")
	out, code, took := m.install(s, "--token", p.token)
	t.Logf("the script took %s", took)
	t.Logf("package: %s", m.out("werbot-server version"))
	require.Zero(t, code, out)
	assert.Contains(t, out, "Gateway connected.")
	assert.Equal(t, "active", strings.TrimSpace(m.sh("systemctl is-active werbot-gateway")))
	assert.Equal(t, "enabled", strings.TrimSpace(m.sh("systemctl is-enabled werbot-gateway")))
	version := m.version() // the instance reports this, not the version of the package (Ruling G12)
	s.waitOnline(t, p.id, host, version)
	m.requireEnvWithoutToken(p.token)
	assert.Equal(t, "werbot", strings.TrimSpace(m.sh("stat -c %U /var/lib/werbot/gateway")), "the gateway's state belongs to the service user")
	assert.Regexp(t, `(?m)^pub:[^:]*:4096:1:`, m.sh(`gpg --show-keys --with-colons /srv/werbot-repo/gpg.key`), "the repository key is RSA 4096")
	if d.family == "rpm" {
		sig := m.sh(`rpm -K /srv/werbot-repo/rpm/"$(uname -m)"/werbot-*.rpm`)
		assert.Contains(t, sig, "signatures OK", "the package is signed with the key dnf imported")
	}

	// again, with a new token: the enrolled gateway does not use it
	t2, t2ID := s.newToken(t, p.id)
	out, code, _ = m.install(s, "--token", t2)
	require.Zero(t, code, out)
	assert.Contains(t, out, "this gateway was enrolled already: it did not use the join token")
	s.waitOnline(t, p.id, host, version)
	assert.Len(t, s.pool(t, p.id).GetInstances(), 1, "a second run adds no instance")
	assert.Zero(t, s.tokenUses(t, p.id, t2ID), "the new token stays unspent")
	assert.EqualValues(t, 1, s.tokenUses(t, p.id, p.tokenID), "the first token was spent once")
	m.requireEnvWithoutToken(t2)
}

// leftovers are the checks of what a good install leaves on a machine of d: the package, the unit, the user,
// the directory of the settings, the key and the source file of the repository. They run on a machine that
// installed (they must all hold) and on one that was refused (none may).
func (d distro) leftovers() []string {
	if d.family == "rpm" {
		return []string{"rpm -q werbot", "systemctl cat werbot-gateway", "getent passwd werbot", "test -d /etc/werbot",
			"test -e /etc/pki/rpm-gpg/RPM-GPG-KEY-werbot", "test -e /etc/yum.repos.d/werbot.repo"}
	}
	return []string{"dpkg -s werbot", "systemctl cat werbot-gateway", "getent passwd werbot", "test -d /etc/werbot",
		"test -e /etc/apt/keyrings/werbot.asc", "test -e /etc/apt/sources.list.d/werbot.list"}
}

// requireInstalled requires every check of leftovers to hold.
func (m *machine) requireInstalled(d distro) {
	m.t.Helper()
	for _, check := range d.leftovers() {
		_, code := m.run(check)
		assert.Zero(m.t, code, "after the install: %s fails", check)
	}
}

// requireNotInstalled requires every check of leftovers to fail.
func (m *machine) requireNotInstalled(d distro) {
	m.t.Helper()
	for _, check := range d.leftovers() {
		_, code := m.run(check)
		assert.NotZero(m.t, code, "after the refusal: %s succeeds", check)
	}
}

// TestInstallRejectsUnsignedRepo: a repository that installs on one machine is refused on another when the
// key named with --repo-key is not the key that signed it: the exit code is 1, no package, no unit, no user and no source file
// of the repository are left (apt on Debian, dnf on Rocky).
func TestInstallRejectsUnsignedRepo(t *testing.T) {
	t.Parallel()
	for _, d := range []distro{debian, rocky} {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			s := needStand(t)
			control := s.newMachine(t, d, "sign-ok-"+d.name)
			p := s.newPool(t, "sign-ok-"+d.name)
			out, code, _ := control.install(s, "--token", p.token)
			require.Zero(t, code, "the signed repository installs: %s", out)
			control.requireInstalled(d) // the checks below hold where the install worked

			m := s.newMachine(t, d, "sign-bad-"+d.name)
			bad := s.newPool(t, "sign-bad-"+d.name)
			m.otherKey("/srv/other.asc")
			out, code, _ = m.installRaw(s, "--token", bad.token, "--repo", repoURL, "--repo-key", "/srv/other.asc")
			assert.Equal(t, 1, code, out)
			assert.Contains(t, out, "cannot install werbot from "+repoURL)
			assert.Regexp(t, "(?i)not signed|signature", out, "the repository is refused for its signature")
			m.requireNotInstalled(d)
			assert.Empty(t, s.pool(t, bad.id).GetInstances(), "no instance of the refused machine")
			assert.Zero(t, s.tokenUses(t, bad.id, bad.tokenID), "the token of the refused machine is unspent")
		})
	}
}

// TestInstallFailedEnrollment: a spent token (it enrolled a gateway before, so the token itself was good)
// ends with 1, a text that says what to do, no join token in gateway.env or anywhere else, and a service that
// is not left enabled and restarting. A new token on the same machine then works.
func TestInstallFailedEnrollment(t *testing.T) {
	t.Parallel()
	s := needStand(t)
	p := s.newPool(t, "spent")
	s.spend(t, p.token)
	m := s.newMachine(t, debian, "spent")

	out, code, took := m.install(s, "--token", p.token)
	t.Logf("the refused script took %s", took)
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "gateway did not start; see journalctl -u werbot-gateway")
	assert.Contains(t, out, "the join token is no longer in "+envFile)
	m.requireNoTokenInEnv(p.token) // an earlier gateway.env is back: on a new machine it names no server
	for _, check := range []string{"systemctl is-enabled --quiet werbot-gateway", "systemctl is-active --quiet werbot-gateway", "test -e /var/lib/werbot/gateway/gateway.json"} {
		_, code := m.run(check)
		assert.NotZero(t, code, "after the refusal: %s succeeds", check)
	}
	for _, in := range s.pool(t, p.id).GetInstances() {
		assert.NotEqual(t, "spent", in.GetHostname(), "the refused machine has an instance")
	}

	next, _ := s.newToken(t, p.id)
	out, code, _ = m.install(s, "--token", next)
	require.Zero(t, code, out)
	s.waitOnline(t, p.id, "spent", m.version())
	m.requireEnvWithoutToken(next)
}

// spend enrolls a gateway with the token and so spends its only use.
func (s *stand) spend(t testing.TB, token string) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "werbot-gateway"}}, key)
	require.NoError(t, err)
	_, err = s.api.Enroll.Enroll(context.Background(), connect.NewRequest(&werbotv1.EnrollRequest{
		JoinToken: token, CsrDer: csr, Hostname: "spender", Version: "1.0.0", Connectors: []string{"ssh"},
	}))
	require.NoError(t, err, "the token enrolls once")
}

// TestInstallUnsupportedDistro: on Alpine the script ends with 1 and "unsupported distribution alpine" and
// changes nothing under /etc, /usr, /var, /root and /opt. The same copy first runs to its argument check
// under the shell of Alpine, so a refusal cannot come from a script that does not run there. The key file
// is named but not read: the distribution is checked first.
func TestInstallUnsupportedDistro(t *testing.T) {
	t.Parallel()
	s := needStand(t)
	script := s.script(t)
	require.Contains(t, string(script), "WERBOT_URL='"+s.url()+"'", "the stand fills in its own address")
	const probe = `find /etc /usr /var /root /opt -xdev 2>/dev/null | sort | md5sum`
	out, err := docker(context.Background(), script, "run", "--rm", "-i", "--name", machinePrefix+"alpine", "--network", "none", "alpine:3.22", "sh", "-c",
		`cat > /tmp/install.sh
		sh /tmp/install.sh; echo "no-arguments=$?"
		before=$(`+probe+`)
		sh /tmp/install.sh --token wjt_x --repo file:///srv/none --repo-key /srv/none.asc; echo "refused=$?"
		[ "$before" = "$(`+probe+`)" ] && echo unchanged`)
	require.NoError(t, err, out)
	assert.Contains(t, out, "install.sh: missing --token")
	assert.Contains(t, out, "no-arguments=2")
	assert.Contains(t, out, "install.sh: unsupported distribution alpine")
	assert.Contains(t, out, "refused=1")
	assert.Contains(t, out, "unchanged")
}
