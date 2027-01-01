//go:build cluster || load || redteam || sshd || compat

package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/test/internal/imagepull"
	"github.com/werbot/werbot/test/internal/p3stand"
)

// standDir is test/cluster, found from this source file so test/load can drive the stand too.
var standDir = func() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Dir(file)
}()

// binDir holds everything the harness writes: builds and certificates.
// CLUSTER_BIN_DIR moves it out of the package directory (EE stands use this
// module read-only from the module cache); compose mounts it through the same
// variable, which every compose call gets as this absolute path.
var binDir = resolveBinDir(os.Getenv("CLUSTER_BIN_DIR"))

// resolveBinDir is dir made absolute, or .bin of the package when dir is empty.
func resolveBinDir(dir string) string {
	if dir == "" {
		return filepath.Join(standDir, ".bin")
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

// Project is the compose project: COMPOSE_PROJECT_NAME (`make e2e-cluster` sets it) or werbot-cluster.
func Project() string {
	if p := os.Getenv("COMPOSE_PROJECT_NAME"); p != "" {
		return p
	}
	return "werbot-cluster"
}

// Helpers that take a testing.TB use context.Background(), not t.Context():
// scenarios call them from t.Cleanup, after t.Context() is canceled.

// Compose runs docker compose on the stand with the Up interpolation environment.
func (s *Stand) Compose(ctx context.Context, args ...string) (string, error) {
	return s.ComposeEnv(ctx, nil, args...)
}

// ComposeEnv is Compose with env overriding the Up interpolation environment.
func (s *Stand) ComposeEnv(ctx context.Context, env map[string]string, args ...string) (string, error) {
	out, err := s.command(ctx, env, args).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("docker compose %s: %w\n%s", strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

// ComposeIn is Compose with stdin; it returns stdout only, and stderr in the
// error (docker compose exec -T: werbot host enroll, the target clients).
func (s *Stand) ComposeIn(ctx context.Context, stdin string, args ...string) (string, error) {
	cmd := s.command(ctx, nil, args)
	cmd.Stdin = strings.NewReader(stdin)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("docker compose %s: %w\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return string(out), nil
}

// pull pulls the images of the services, all enabled ones when none is named, with
// the retry of scripts/pull.sh.
func (s *Stand) pull(ctx context.Context, services ...string) error {
	cmd := s.command(ctx, nil, append([]string{"pull"}, services...))
	return imagepull.Run(ctx, cmd.Env, cmd.Args...)
}

// command is docker compose args on both compose files of the stand (the
// phase-3 targets are under the profile p3) and Options.Files after them,
// with the Up interpolation environment and env over it. down always covers
// the profiles p3 and copy: an earlier run never leaves its containers behind.
func (s *Stand) command(ctx context.Context, env map[string]string, args []string) *exec.Cmd {
	full := []string{"compose", "-p", s.project, "-f", filepath.Join(standDir, "docker-compose.yaml"),
		"-f", filepath.Join(standDir, "..", "targets", "phase3.yaml")}
	for _, f := range s.files {
		full = append(full, "-f", f)
	}
	if len(args) > 0 && args[0] == "down" {
		full = append(full, "--profile", "p3", "--profile", "copy")
	}
	cmd := exec.CommandContext(ctx, "docker", append(full, args...)...) //nolint:gosec // fixed binary, arguments from the harness
	cmd.Env = append(os.Environ(), "CLUSTER_BIN_DIR="+binDir)
	for _, m := range []map[string]string{s.env, env} {
		for k, v := range m {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	return cmd
}

// Addr is the published host address of a container port: "127.0.0.1:N".
// Host ports change when a container restarts; resolve them again after each restart.
func (s *Stand) Addr(t testing.TB, service string, port int) string {
	t.Helper()
	addr, err := s.port(context.Background(), service, port)
	require.NoError(t, err)
	return addr
}

func (s *Stand) port(ctx context.Context, service string, port int) (string, error) {
	out, err := s.Compose(ctx, "port", service, fmt.Sprint(port))
	if err != nil {
		return "", err
	}
	addr := strings.TrimSpace(out)
	if addr == "" || strings.HasSuffix(addr, ":0") {
		return "", fmt.Errorf("%s:%d is not published", service, port)
	}
	return addr, nil
}

// Container is the docker inspect state of a service container.
type Container struct {
	PID       int
	Running   bool
	StartedAt time.Time
	Networks  []string // sorted network names
}

// Container inspects the container of service, stopped or running.
func (s *Stand) Container(t testing.TB, service string) Container {
	t.Helper()
	c, err := s.inspect(context.Background(), service)
	require.NoError(t, err)
	return c
}

func (s *Stand) inspect(ctx context.Context, service string) (Container, error) {
	id, err := s.Compose(ctx, "ps", "-a", "-q", service)
	if err != nil {
		return Container{}, err
	}
	if id = strings.TrimSpace(id); id == "" {
		return Container{}, fmt.Errorf("no container for %s", service)
	}
	out, err := exec.CommandContext(ctx, "docker", "inspect", id).Output() //nolint:gosec // fixed binary, container id from compose
	if err != nil {
		return Container{}, fmt.Errorf("docker inspect %s: %w", service, err)
	}
	var v []struct {
		State struct {
			Pid       int
			Running   bool
			StartedAt time.Time
		}
		NetworkSettings struct {
			Networks map[string]struct{}
		}
	}
	if err := json.Unmarshal(out, &v); err != nil || len(v) != 1 {
		return Container{}, fmt.Errorf("docker inspect %s: %d entries, %v", service, len(v), err)
	}
	c := Container{PID: v[0].State.Pid, Running: v[0].State.Running, StartedAt: v[0].State.StartedAt}
	for name := range v[0].NetworkSettings.Networks {
		c.Networks = append(c.Networks, name)
	}
	slices.Sort(c.Networks)
	return c, nil
}

// CertDir holds the stand's certificates (p3stand.WriteCerts): the servers
// and gateways mount it at /certs and trust its ca.pem.
var CertDir = filepath.Join(binDir, "certs")

// buildStand builds into the bin directory what the stand mounts and runs
// before Up starts any container.
func buildStand(ctx context.Context) error {
	env, err := linuxEnv(ctx)
	if err != nil {
		return err
	}
	if err := buildTargets(ctx, env); err != nil {
		return err
	}
	return buildWerbot(ctx) // werbot connect on this host (scenario 14, L1)
}

// buildTargets builds the static echo target (ruling C5), SSH target
// (stage 16 ruling G3), web application and fake cloud API
// (test/targets/apps.yaml) with env (linuxEnv: the docker server's
// architecture) into the bin directory, and writes the certificates, that of
// the cloud API too, before any container that trusts them starts.
func buildTargets(ctx context.Context, env []string) error {
	for _, pkg := range []string{"echotarget", "sshtarget", "httpecho", "cloudapi/cmd"} {
		name, _, _ := strings.Cut(pkg, "/")
		if err := goBuild(ctx, env, filepath.Join(binDir, name), "./internal/e2e/"+pkg); err != nil {
			return err
		}
	}
	return p3stand.WriteCerts(CertDir, append([]string{"cloudapi"}, p3stand.CertNames...)...)
}

// BuildWerbotLinux builds werbot for the docker server's architecture into
// werbot-linux of the bin directory, the binary the phase-3 hosts mount.
func BuildWerbotLinux(ctx context.Context) error {
	env, err := linuxEnv(ctx)
	if err != nil {
		return err
	}
	return goBuild(ctx, env, filepath.Join(binDir, "werbot-linux"), "./cmd/werbot")
}

// linuxEnv is the build environment of a static binary for the docker server's architecture.
func linuxEnv(ctx context.Context) ([]string, error) {
	arch, err := exec.CommandContext(ctx, "docker", "version", "-f", "{{.Server.Arch}}").Output()
	if err != nil {
		return nil, fmt.Errorf("docker version: %w", err)
	}
	return []string{"CGO_ENABLED=0", "GOOS=linux", "GOARCH=" + strings.TrimSpace(string(arch))}, nil
}

// goBuild builds pkg of this module into out with env added to the
// environment; the module directory is only read.
func goBuild(ctx context.Context, env []string, out, pkg string) error {
	cmd := exec.CommandContext(ctx, "go", "build", "-o", out, pkg) //nolint:gosec // fixed binary, package and output from the harness
	cmd.Dir = filepath.Join(standDir, "..", "..")
	cmd.Env = append(os.Environ(), env...)
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build %s: %w\n%s", pkg, err, b)
	}
	return nil
}
