//go:build sshd

package sshd_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/test/cluster"
	"github.com/werbot/werbot/test/internal/imagepull"
)

// sshdDir is test/sshd, found from this source file: the Dockerfile and the module root.
var sshdDir = func() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Dir(file)
}()

// run runs docker with stdin and returns its combined output and exit code;
// err is set only when docker could not run.
func run(stdin string, args ...string) (string, int, error) {
	cmd := exec.Command("docker", args...) //nolint:gosec // fixed binary, arguments from the test
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return string(out), ee.ExitCode(), nil
	}
	return string(out), 0, err
}

// docker is run that fails the test when docker could not run.
func docker(t testing.TB, stdin string, args ...string) (string, int) {
	t.Helper()
	out, code, err := run(stdin, args...)
	require.NoError(t, err, "docker %s", strings.Join(args, " "))
	return out, code
}

// dockerOK is docker without stdin that must exit 0.
func dockerOK(t testing.TB, args ...string) string {
	t.Helper()
	out, code := docker(t, "", args...)
	require.Zero(t, code, "docker %s:\n%s", strings.Join(args, " "), out)
	return out
}

// upStand starts the cluster stand under COMPOSE_PROJECT_NAME (make e2e-sshd
// sets it) and removes it with the test when the test passed; a failed
// stand stays for inspection (make e2e-sshd removes it after saving its logs).
func upStand(t *testing.T) *cluster.Stand {
	t.Helper()
	st, err := cluster.Up(context.Background(), cluster.Options{})
	require.NoError(t, err, "cluster stand; remove it with: docker compose -p %s -f test/cluster/docker-compose.yaml down -v", cluster.Project())
	t.Cleanup(func() {
		if !t.Failed() {
			require.NoError(t, st.Down(context.Background()))
		}
	})
	return st
}

// buildWerbot builds werbot for the docker server's architecture (Ruling G12).
func buildWerbot(t *testing.T) string {
	t.Helper()
	arch := strings.TrimSpace(dockerOK(t, "version", "-f", "{{.Server.Arch}}"))
	bin := filepath.Join(t.TempDir(), "werbot")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/werbot") //nolint:gosec // fixed binary, output in the test temp dir
	cmd.Dir = filepath.Join(sshdDir, "..", "..")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build werbot:\n%s", out)
	return bin
}

// buildImage builds the sshd image of version from base; the image is
// removed with the test, after the containers that use it.
func buildImage(t *testing.T, version, base string) {
	t.Helper()
	image := "werbot-sshd-" + version + ":test"
	t.Cleanup(func() { _, _ = docker(t, "", "rmi", "-f", image) })
	require.NoError(t, imagepull.Run(t.Context(), nil, base))
	dockerOK(t, "build", "-q", "--build-arg", "BASE="+base, "-t", image, sshdDir)
}

// startSSHD runs sshd of version's image as PID 1 on port in the network
// namespace of netns (the server1 container) with werbot at /usr/bin/werbot,
// and waits until it listens. A container of the same name left by a killed
// run is removed first; the container is removed with the test, its sshd
// log printed when the test failed.
func startSSHD(t *testing.T, version, netns, bin string, port uint32) string {
	t.Helper()
	image := "werbot-sshd-" + version + ":test"
	name := fmt.Sprintf("werbot-sshd-%s-%d", version, port)
	docker(t, "", "rm", "-f", name)
	t.Cleanup(func() {
		if t.Failed() {
			logs, _, _ := run("", "logs", name)
			t.Logf("sshd log of %s:\n%s", name, logs)
		}
		_, _ = docker(t, "", "rm", "-f", name)
	})
	// absolute path: sshd re-executes itself from argv[0] on SIGHUP
	dockerOK(t, "run", "-d", "--name", name, "--network", "container:"+netns, image, "/usr/sbin/sshd", "-D", "-e", "-p", fmt.Sprint(port))
	dockerOK(t, "cp", bin, name+":/usr/bin/werbot")
	waitListening(t, name, 1)
	return name
}

// hup makes sshd in container c re-read its configuration and waits until
// it listens again.
func hup(t *testing.T, c string) {
	t.Helper()
	n := strings.Count(dockerOK(t, "logs", c), "Server listening on 0.0.0.0")
	dockerOK(t, "exec", c, "kill", "-HUP", "1")
	waitListening(t, c, n+1)
}

// waitListening waits until the log of c holds n "Server listening" lines.
func waitListening(t *testing.T, c string, n int) {
	t.Helper()
	await(t, "sshd in "+c+" listening", func() (string, bool) {
		logs, _, _ := run("", "logs", c)
		return logs, strings.Count(logs, "Server listening on 0.0.0.0") >= n
	})
}

// containerID is the container id of a stand service.
func containerID(t *testing.T, st *cluster.Stand, service string) string {
	t.Helper()
	out, err := st.Compose(context.Background(), "ps", "-q", service)
	require.NoError(t, err)
	id := strings.TrimSpace(out)
	require.NotEmpty(t, id, "no container for %s", service)
	return id
}
