package deploy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Both package managers get the key and the options that keep signature checks on.
func TestInstallRepository(t *testing.T) {
	m := newMachine(t)
	code, out := m.run("install_package")
	require.Equal(t, 0, code, out)
	assert.Equal(t, "NEWKEY\n", m.read("werbot.asc"))
	assert.Equal(t, "deb [signed-by="+m.dir+"/werbot.asc] https://pkg.example.test/apt stable main\n", m.read("werbot.list"))
	calls := strings.Split(strings.TrimSpace(m.read("calls")), "\n")
	require.Len(t, calls, 2)
	for _, c := range calls {
		assert.Contains(t, c, "-o Acquire::AllowInsecureRepositories=false -o APT::Get::AllowUnauthenticated=false")
	}

	m = newMachine(t)
	m.setup = "family=rpm key_file=$YUM_KEY source_file=$YUM_REPO"
	code, out = m.run("install_package")
	require.Equal(t, 0, code, out)
	assert.Equal(t, "NEWKEY\n", m.read("RPM-GPG-KEY-werbot"))
	assert.Contains(t, m.read("werbot.repo"), "\nenabled=1\ngpgcheck=1\nrepo_gpgcheck=1\ngpgkey=file://"+m.dir+"/RPM-GPG-KEY-werbot\n")
	assert.Equal(t, "dnf -y --repo=werbot --refresh install werbot\n", m.read("calls"))
}

// A failed installation leaves the repository of the machine as it was.
func TestInstallPutsRepositoryBack(t *testing.T) {
	for name, tc := range map[string]struct{ setup, fails, key, source string }{
		"deb": {"", "apt-fails", "werbot.asc", "werbot.list"},
		"rpm": {"family=rpm key_file=$YUM_KEY source_file=$YUM_REPO", "dnf-fails", "RPM-GPG-KEY-werbot", "werbot.repo"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			m.setup = tc.setup
			m.write(tc.fails, "E: not signed\n")
			code, out := m.run("install_package")
			assert.Equal(t, 1, code)
			assert.Contains(t, out, "cannot install werbot from https://pkg.example.test")
			assert.NoFileExists(t, filepath.Join(m.dir, tc.key))
			assert.NoFileExists(t, filepath.Join(m.dir, tc.source))

			m.write(tc.key, "OLDKEY\nline 2\n")
			m.write(tc.source, "old source\n")
			code, _ = m.run("install_package")
			assert.Equal(t, 1, code)
			assert.Equal(t, "OLDKEY\nline 2\n", m.read(tc.key))
			assert.Equal(t, "old source\n", m.read(tc.source))
		})
	}
}

func TestInstallWaitsForPackageLists(t *testing.T) {
	m := newMachine(t)
	m.write("apt-fails", "E: Could not get lock /var/lib/apt/lists/lock. It is held by process 7\n")
	m.write("on-sleep", `rm -f "$M/apt-fails"`)
	code, out := m.run("install_package")
	assert.Equal(t, 0, code, out)
	assert.Equal(t, 1, strings.Count(m.read("calls"), "sleep"))

	m = newMachine(t)
	m.write("apt-fails", "E: Could not get lock /var/lib/apt/lists/lock. It is held by process 7\n")
	code, out = m.run("install_package")
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "held by process 7")

	m = newMachine(t)
	m.write("apt-fails", "E: not signed\n")
	code, _ = m.run("install_package")
	assert.Equal(t, 1, code)
	assert.NotContains(t, m.read("calls"), "sleep", "only the lock is worth a wait")
}

// A unit of the administrator, or a masked one, is not touched.
func TestInstallOwnUnit(t *testing.T) {
	for file, ok := range map[string]bool{
		"":                                  true,
		"/usr/lib/systemd/system/w.service": true,
		"/lib/systemd/system/w.service":     true,
		"/etc/systemd/system/w.service":     false, // masked as well
		"/usr/local/lib/systemd/system/w.service": false,
		"/run/systemd/system/w.service":           false,
	} {
		m := newMachine(t)
		m.write("unit-file", file+"\n")
		code, out := m.run("check_unit")
		assert.Equal(t, ok, code == 0, file)
		assert.Equal(t, !ok, strings.Contains(out, file+" replaces the unit of the package"), file)
	}
}

// systemd reads a unit file only when it is told to.
func TestInstallOwnUnitNotLoaded(t *testing.T) {
	m := newMachine(t)
	m.write("unit-new", "/etc/systemd/system/w.service\n")
	code, out := m.run("check_unit")
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "/etc/systemd/system/w.service replaces the unit of the package")
}

// A gateway of another server is refused: it would not use the token. The CA
// names the server, not its address.
func TestInstallOtherServer(t *testing.T) {
	ca := []byte("certificate of the CA, longer than one line of a PEM file has room for in its 64 columns")
	pin := func(der []byte) string { sum := sha256.Sum256(der); return "wjt_secret." + hex.EncodeToString(sum[:]) }
	own, other := pin(ca), pin([]byte("another CA"))
	for name, tc := range map[string]struct {
		state, token string
		refused      bool
	}{
		"this server":               {enrolled, own, false},
		"another server":            {enrolled, other, true},
		"another server, cut token": {enrolled, other[:len(other)-1], false},
		"not enrolled":              {"", other, false},
	} {
		m := newMachine(t)
		require.NoError(t, os.Mkdir(filepath.Join(m.dir, "data"), 0o700))
		m.write("data/ca.crt", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca})))
		m.write("gateway.json", tc.state)
		m.setup = "token=" + tc.token + " WERBOT_URL=https://new.example.test"
		code, out := m.run("check_identity; echo goes on")
		assert.Equal(t, tc.refused, code == 1, name)
		assert.Equal(t, !tc.refused, strings.Contains(out, "goes on"), name)
		assert.Equal(t, tc.refused, strings.Contains(out, "this gateway belongs to another Werbot server (https://ui.example.test:8443): to move it here, remove "+m.dir+"/gateway.json and run again"), name)
		assert.Empty(t, m.read("calls"), name)
	}
}

func TestInstallKeyFile(t *testing.T) {
	m := newMachine(t)
	m.setup = "token_file='' repo_key=$M/own.asc"
	code, out := m.run("read_files")
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "cannot read "+m.dir+"/own.asc")
	m.write("own.asc", "not a key\n")
	code, out = m.run("read_files")
	assert.Equal(t, 1, code)
	assert.Contains(t, out, m.dir+"/own.asc holds no public key in ASCII armor")
	m.write("own.asc", "-----BEGIN PGP PUBLIC KEY BLOCK-----\nx\n")
	code, out = m.run(`read_files; echo "$key"`)
	assert.Equal(t, 0, code, out)
	assert.Contains(t, out, "BLOCK-----\nx\n")
	m.setup = "token_file='' repo_key='' WERBOT_KEY='not a key'"
	code, out = m.run("read_files")
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "install.sh: the key of this server holds no public key in ASCII armor")
}

// werbot host enroll reloads sshd: one that is down or has a broken
// configuration ends the run before the first change.
func TestInstallChecksSSHD(t *testing.T) {
	m := newMachine(t)
	code, out := m.run("check_sshd")
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "--with-host needs a running SSH server")
	m.write("active", "")
	code, out = m.run("check_sshd")
	assert.Equal(t, 0, code, out)
	m.write("sshd-fails", "line 3: Bad configuration option\n")
	code, out = m.run("check_sshd")
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "repair it before --with-host: line 3: Bad configuration option")
}

// The package follows the server, but never down without --version.
func TestInstallPickVersion(t *testing.T) {
	for name, tc := range map[string]struct{ server, flag, installed, want string }{
		"same release":           {"1.5.0", "", "", "[1.5.0]"},
		"newest":                 {"", "", "1.9.0", "[]"},
		"upgrade":                {"1.10.0", "", "1.9.3", "[1.10.0]"},
		"installed already":      {"1.5.0", "", "1.5.0", "[1.5.0]"},
		"snapshot installed":     {"1.2.1", "", "1.2.1~next", "[1.2.1]"},
		"newer installed":        {"1.5.0", "", "1.5.1", "werbot 1.5.1 is installed and newer than this server (1.5.0)"},
		"downgrade by name":      {"1.5.0", "1.4.2", "1.5.1", "[1.4.2]"},
		"minor":                  {"1.5", "", "", "[1.5.*]"},
		"minor, patch installed": {"1.5", "", "1.5.7", "[1.5.*]"},
		"minor, older installed": {"1.10", "", "1.9.7", "[1.10.*]"},
		"minor, newer installed": {"1.5", "", "1.10.0", "werbot 1.10.0 is installed and newer than this server (1.5)"},
		"minor, version by name": {"1.5", "1.5.2", "1.6.0", "[1.5.2]"},
	} {
		for _, family := range []string{"deb", "rpm"} {
			t.Run(name+"/"+family, func(t *testing.T) {
				m := newMachine(t)
				if tc.installed != "" {
					m.write("installed", "installed "+tc.installed+"\n")
				}
				m.setup = "family=" + family + " WERBOT_VERSION='" + tc.server + "' version='" + tc.flag + "'"
				code, out := m.run(`pick_version; echo "[$version]"`)
				assert.Contains(t, out, tc.want)
				assert.Equal(t, strings.HasPrefix(tc.want, "["), code == 0)
			})
		}
	}
}
