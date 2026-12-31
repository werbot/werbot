//go:build install

package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// distro is a system of the install tests: its image is built from Dockerfile.<name>.
type distro struct{ name, family, dockerfile, base string }

var (
	debian = distro{name: "debian", family: "deb", dockerfile: "debian", base: "debian:13"}
	ubuntu = distro{name: "ubuntu", family: "deb", dockerfile: "debian", base: "ubuntu:24.04"} // the same Dockerfile
	rocky  = distro{name: "rocky", family: "rpm", dockerfile: "rocky"}

	distros = []distro{debian, ubuntu, rocky}
)

// alpineImage is a system that install.sh refuses.
const alpineImage = "alpine:3.22"

func (d distro) image() string { return project + "-" + d.name }

// build builds the image; the Dockerfile comes through stdin, so the build has no context.
func (d distro) build(ctx context.Context) error {
	b, err := os.ReadFile(filepath.Join(root, "test", "install", "Dockerfile."+d.dockerfile))
	if err != nil {
		return err
	}
	out, err := docker(ctx, b, "build", "-q", "-t", d.image(), "--build-arg", "BASE="+d.base, "-")
	if err != nil {
		return fmt.Errorf("image %s: %w\n%s", d.name, err, out)
	}
	return nil
}

// machinesLog collects the journals of the machines of failed tests (the CI job uploads it).
var (
	machinesLog = filepath.Join(root, "test", "install", "machines.log")
	logMu       sync.Mutex
)

// bootMax is how long systemd of a machine has to finish its start; it takes about 2 s.
const bootMax = 90 * time.Second

// machine is a systemd container in the network of the stand with the local repository.
type machine struct {
	t    *testing.T
	name string // container
	host string // host name
}

// newMachine starts a machine of d called host, waits until systemd has started and opens the way to the
// server: the stand's address is a loopback address, so socat on the machine's loopback leads to it.
// The container stays until the run ends (TestMain, the Makefile): its address must not go to a later machine
// while the organization still knows the host that had it. A failed test prints what the gateway logged.
func (s *stand) newMachine(t *testing.T, d distro, host string) *machine {
	t.Helper()
	m := &machine{t: t, name: machinePrefix + host, host: host}
	ctx := context.Background()
	t.Cleanup(func() {
		if t.Failed() {
			m.dumpLogs()
		}
	})
	out, err := docker(ctx, nil, "run", "-d", "--name", m.name, "--hostname", host, "--network", network,
		"--privileged", "--cgroupns=host", "--tmpfs", "/run", "--tmpfs", "/run/lock",
		"-v", s.repo+":/srv/werbot-repo:ro", d.image())
	require.NoError(t, err, out)
	// degraded is the state of a container: systemd-modules-load cannot load modules there
	within(t, bootMax, "systemd of "+host+" has started", func() error {
		state, _ := m.run("systemctl is-system-running --wait")
		if state = strings.TrimSpace(state); state != "running" && state != "degraded" {
			return fmt.Errorf("state %q", state)
		}
		return nil
	})
	for _, p := range [][2]string{{s.port, "8080"}, {"8443", "8443"}} { // the web and the tunnel port of the server
		m.start("socat TCP-LISTEN:" + p[0] + ",bind=127.0.0.1,fork,reuseaddr TCP:server:" + p[1])
	}
	within(t, 30*time.Second, "the server answers on the machine's loopback", func() error {
		_, code := m.run("curl -fsS -o /dev/null " + s.url() + "/install.sh")
		if code != 0 {
			return fmt.Errorf("curl exit %d", code)
		}
		return nil
	})
	return m
}

// execMax bounds one command on a machine; the longest, the install script, ends within 70 s.
const execMax = 5 * time.Minute

// exec runs a shell script on the machine as root with a time limit. stdout and stderr come apart: the
// output of a command that a test compares or parses is stdout alone, stderr is for the failure text.
func (m *machine) exec(script string, args ...string) (stdout, stderr string, code int) {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), execMax)
	defer cancel()
	stdout, stderr, err := split(dockerCmd(ctx, nil, append([]string{"exec", "-i", m.name, "sh", "-c", script, "sh"}, args...)...))
	return stdout, stderr, m.exitCode(err, stderr)
}

// exitCode is 0 for no error and the exit status of the command; anything else (docker itself failed) fails the test.
func (m *machine) exitCode(err error, output string) int {
	m.t.Helper()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee):
		return ee.ExitCode()
	}
	require.NoError(m.t, err, output)
	return -1
}

// run is exec without stderr: the stdout and the exit code.
func (m *machine) run(script string, args ...string) (string, int) {
	m.t.Helper()
	stdout, _, code := m.exec(script, args...)
	return stdout, code
}

// runAll runs the script and returns both streams in the order they were written, for a text a person reads
// or a test looks for (the messages of install.sh are on stderr, those of apt on stdout).
func (m *machine) runAll(script string, args ...string) (string, int) {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), execMax)
	defer cancel()
	out, err := docker(ctx, nil, append([]string{"exec", "-i", m.name, "sh", "-c", script, "sh"}, args...)...)
	return out, m.exitCode(err, out)
}

// out is the trimmed stdout of a command that may fail; the exit code does not matter.
func (m *machine) out(script string) string {
	m.t.Helper()
	stdout, _ := m.run(script)
	return strings.TrimSpace(stdout)
}

// sh runs script and returns its stdout; a failure of the script fails the test and shows both streams.
func (m *machine) sh(script string) string {
	m.t.Helper()
	stdout, stderr, code := m.exec(script)
	require.Zero(m.t, code, "%s: %s%s", script, stdout, stderr)
	return stdout
}

// start runs a command in the background, outside systemd.
func (m *machine) start(command string) {
	m.t.Helper()
	out, err := docker(context.Background(), nil, "exec", "-d", m.name, "sh", "-c", command)
	require.NoError(m.t, err, out)
}

// install runs the script as the user does, from the server of the stand, with the repository and the key
// of the tests, and returns its output, its exit code and how long it took.
func (m *machine) install(s *stand, args ...string) (out string, code int, took time.Duration) {
	m.t.Helper()
	return m.installRaw(s, append(args, "--repo", repoURL, "--repo-key", repoKey)...)
}

// installRaw is install with exactly the arguments given.
func (m *machine) installRaw(s *stand, args ...string) (out string, code int, took time.Duration) {
	m.t.Helper()
	return m.installVia(s, "cat", args...)
}

// installVia is installRaw with the script passed through the shell command filter on its way (a copy of
// the script with another address, for example).
func (m *machine) installVia(s *stand, filter string, args ...string) (out string, code int, took time.Duration) {
	m.t.Helper()
	start := time.Now()
	out, code = m.runAll(`url=$1; filter=$2; shift 2; curl -fsSL "$url/install.sh" | sh -c "$filter" | sh -s -- "$@"`, append([]string{s.url(), filter}, args...)...)
	return out, code, time.Since(start)
}

// version is the version werbot-server of the machine reports (Ruling G12): the instance reports the same.
func (m *machine) version() string {
	m.t.Helper()
	f := strings.Fields(m.sh("werbot-server version"))
	require.GreaterOrEqual(m.t, len(f), 2)
	return f[1]
}

// dumpLogs prints the journal of the gateway of a failed test, never the files that may hold a token.
func (m *machine) dumpLogs() {
	out, _ := m.runAll("journalctl -u werbot-gateway --no-pager -n 60; systemctl status werbot-gateway --no-pager")
	m.t.Logf("%s: journal of werbot-gateway:\n%s", m.host, out)
	logMu.Lock() // the CI job uploads this file when the run fails
	defer logMu.Unlock()
	if f, err := os.OpenFile(machinesLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil { //nolint:gosec // a fixed path of this tree
		_, _ = fmt.Fprintf(f, "== %s (%s)\n%s\n", m.host, m.t.Name(), out)
		_ = f.Close()
	}
}

// otherKey writes the public key of a key pair made now, one that signed nothing of the repository, to path.
func (m *machine) otherKey(path string) {
	m.t.Helper()
	m.sh(`export GNUPGHOME=$(mktemp -d)
		gpg --batch --quiet --passphrase '' --quick-generate-key other rsa2048 sign never 2>/dev/null
		gpg --armor --export other > ` + path)
}

// fsum is a checksum of the names under the directories the installation changes.
func (m *machine) fsum() string {
	m.t.Helper()
	return m.sh(`find /etc /usr /var /root /opt -xdev 2>/dev/null | sort | md5sum`)
}
