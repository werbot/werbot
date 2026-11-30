package hostagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const badOption = "/etc/ssh/sshd_config line 1: Bad configuration option: Bogus"

func TestEnrollRollback(t *testing.T) {
	a := newAgent(t)
	a.run.then(sshdCheck, reply{}, reply{out: badOption, err: errExit})
	err := a.enroll(t, EnrollOptions{})
	require.ErrorContains(t, err, "sshd -t failed, changes rolled back: "+badOption)
	assert.Equal(t, origConfig, a.file(t, DefaultSSHDConfig))
	assert.Equal(t, os.FileMode(0o640), a.mode(t, DefaultSSHDConfig))
	assert.NoDirExists(t, a.root+Dir)
	assert.Equal(t, []string{sshdCheck, sshdDump, "hostname -f", sshdCheck}, a.run.calls, "no reload, no systemctl")

	// Files of an earlier enroll get their bytes and modes back.
	a = newAgent(t)
	require.NoError(t, a.enroll(t, EnrollOptions{}))
	require.NoError(t, os.Chmod(a.root+Dir+"/target_ca.pub", 0o600))
	before := map[string]string{}
	for _, p := range []string{DefaultSSHDConfig, Dir + "/target_ca.pub", Dir + "/ssh_host_ed25519_key-cert.pub", Dir + "/sshd_werbot.conf", Dir + "/host.json"} {
		before[p] = a.file(t, p)
	}
	a.hosts.targets = append(a.hosts.targets, authorized(newSigner(t).PublicKey()))
	a.run.then(sshdCheck, reply{}, reply{out: badOption, err: errExit})
	require.ErrorContains(t, a.enroll(t, EnrollOptions{}), "sshd -t failed, changes rolled back")
	for p, want := range before {
		assert.Equal(t, want, a.file(t, p), p)
	}
	assert.Equal(t, os.FileMode(0o600), a.mode(t, Dir+"/target_ca.pub"))
	assertNoTemp(t, a.root+Dir)
}

func TestEnrollWriteFailureRollsBack(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	a := newAgent(t)
	etc := filepath.Join(a.root, "etc/ssh")
	require.NoError(t, os.Mkdir(filepath.Join(a.root, Dir), 0o755)) //nolint:gosec // a test temp directory
	require.NoError(t, os.Chmod(etc, 0o555))                        //nolint:gosec // read-only, so the Include write into sshd_config fails
	t.Cleanup(func() { _ = os.Chmod(etc, 0o755) })                  //nolint:gosec // a test temp directory
	require.Error(t, a.enroll(t, EnrollOptions{}))
	entries, err := os.ReadDir(filepath.Join(a.root, Dir))
	require.NoError(t, err)
	assert.Empty(t, entries, "the files written before the failure are removed")
	assert.Equal(t, origConfig, a.file(t, DefaultSSHDConfig))
	assert.NotContains(t, a.run.calls[len(a.run.calls)-1], "sshd -t", "no check after a failed write")
}

func TestRenewRollback(t *testing.T) {
	a := newAgent(t)
	require.NoError(t, a.enroll(t, EnrollOptions{}))
	cert, ca, state := a.file(t, Dir+"/ssh_host_ed25519_key-cert.pub"), a.file(t, Dir+"/target_ca.pub"), a.file(t, Dir+"/host.json")
	a.hosts.targets = append(a.hosts.targets, authorized(newSigner(t).PublicKey()))
	a.run.calls = nil
	a.run.then(sshdCheck, reply{out: badOption, err: errExit})
	require.ErrorContains(t, Renew(context.Background(), a.env), "sshd -t failed, changes rolled back")
	assert.Equal(t, cert, a.file(t, Dir+"/ssh_host_ed25519_key-cert.pub"))
	assert.Equal(t, ca, a.file(t, Dir+"/target_ca.pub"))
	assert.Equal(t, state, a.file(t, Dir+"/host.json"))
	assert.Equal(t, []string{sshdCheck}, a.run.calls)
}

func TestEnrollPreflight(t *testing.T) {
	a := newAgent(t)
	a.run.then(sshdCheck, reply{out: badOption, err: errExit})
	require.EqualError(t, a.enroll(t, EnrollOptions{}), "sshd_config is invalid before changes: "+badOption)
	assertUntouched(t, a)

	a = newAgent(t)
	a.run.then(sshdDump, reply{out: "trustedusercakeys /etc/ssh/ca.pub\nhostkey /etc/ssh/ssh_host_ed25519_key\n"})
	require.EqualError(t, a.enroll(t, EnrollOptions{}),
		"sshd_config already sets TrustedUserCAKeys /etc/ssh/ca.pub; merge it into /etc/ssh/werbot/target_ca.pub")
	assertUntouched(t, a)

	a = newAgent(t)
	a.run.then(sshdDump, reply{out: "x", err: errExit})
	require.ErrorContains(t, a.enroll(t, EnrollOptions{}), "sshd -T")
	assertUntouched(t, a)

	a = newAgent(t)
	require.EqualError(t, a.enroll(t, EnrollOptions{SSHDConfig: "etc/ssh/sshd_config"}), "--sshd-config must be an absolute path")
	assertUntouched(t, a)
	assert.Empty(t, a.run.calls)

	a = newAgent(t)
	a.run.then(sshdDump, reply{out: "trustedusercakeys /etc/ssh/werbot/target_ca.pub\nhostkey /etc/ssh/ssh_host_ed25519_key\n"})
	require.NoError(t, a.enroll(t, EnrollOptions{}))
}

func TestEnrollPreflightHostKey(t *testing.T) {
	for _, out := range []string{
		"trustedusercakeys none\nhostkey /etc/ssh/ssh_host_rsa_key\n",
		"trustedusercakeys none\nhostkey /etc/ssh/ssh_host_ed25519_key.old\n",
		"trustedusercakeys none\n",
	} {
		a := newAgent(t)
		a.run.then(sshdDump, reply{out: out})
		require.EqualError(t, a.enroll(t, EnrollOptions{}), "sshd does not use /etc/ssh/ssh_host_ed25519_key")
		assertUntouched(t, a)
	}
}

func TestEnrollKeepsSymlink(t *testing.T) {
	a := newAgent(t)
	realCfg := filepath.Join(a.root, "etc/ssh/sshd_config.real")
	writeTest(t, realCfg, origConfig, 0o600)
	link := filepath.Join(a.root, DefaultSSHDConfig)
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink("sshd_config.real", link))

	require.NoError(t, a.enroll(t, EnrollOptions{}))
	target, err := os.Readlink(link)
	require.NoError(t, err)
	assert.Equal(t, "sshd_config.real", target, "sshd_config stays a symlink")
	b, err := os.ReadFile(realCfg) //nolint:gosec // a test temp directory
	require.NoError(t, err)
	assert.Equal(t, IncludeLine+"\n"+origConfig, string(b))

	a.run.then(sshdCheck, reply{}, reply{out: badOption, err: errExit})
	require.Error(t, a.enroll(t, EnrollOptions{}))
	target, err = os.Readlink(link)
	require.NoError(t, err)
	assert.Equal(t, "sshd_config.real", target, "rollback keeps the symlink")
}

func TestEnrollPreservesMode(t *testing.T) {
	a := newAgent(t)
	cfg := filepath.Join(a.root, DefaultSSHDConfig)
	before := owner(t, cfg)
	require.NoError(t, a.enroll(t, EnrollOptions{}))
	assert.Equal(t, os.FileMode(0o640), a.mode(t, DefaultSSHDConfig))
	assert.Equal(t, before, owner(t, cfg))

	a.run.then(sshdCheck, reply{}, reply{out: badOption, err: errExit})
	require.NoError(t, os.Chmod(cfg, 0o604)) //nolint:gosec // a mode the rollback must restore
	require.Error(t, a.enroll(t, EnrollOptions{}))
	assert.Equal(t, os.FileMode(0o604), a.mode(t, DefaultSSHDConfig))
	assert.Equal(t, before, owner(t, cfg))
}

func TestHasInclude(t *testing.T) {
	assert.True(t, hasInclude("Port 22\n  "+IncludeLine+"  \n"))
	assert.False(t, hasInclude("# "+IncludeLine+"\n"))
	assert.False(t, hasInclude("Include /etc/ssh/sshd_config.d/*.conf\n"))
}

// assertUntouched checks that a refused enroll called no API and wrote nothing.
func assertUntouched(t *testing.T, a *agent) {
	t.Helper()
	assert.Empty(t, a.hosts.enrolls, "no API call")
	assert.Equal(t, origConfig, a.file(t, DefaultSSHDConfig))
	assert.NoDirExists(t, a.root+Dir)
}

func assertNoTemp(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), "."), e.Name())
	}
}
