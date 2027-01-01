//go:build install

// Package install runs deploy/install.sh on clean Debian, Ubuntu and Rocky machines (systemd in a
// privileged container) against a Werbot server of this tree, with the local package repository of
// make pkg-repo-local (dist/repo). The server and its database are the stand of
// deploy/e2e/docker-compose.yaml with docker-compose.override.yaml, project werbot-install; a machine is
// one docker run in that network and is removed with its test. Nothing leaves this computer: the
// distribution packages the images need come at image build, the Werbot packages from dist/repo.
// The tests of different systems run side by side and share the stand; every test makes its own gateway
// pool and tokens.
package install

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/test/internal/imagepull"
)

const (
	project       = "werbot-install"
	network       = project + "_public" // the compose network machines join
	machinePrefix = project + "-m-"     // names of the machine containers: Makefile and TestMain remove them by it
	aliceEmail    = "alice@example.com"
	alicePassword = "install-password-42"
	sessionCookie = "werbot_session" // WERBOT_ENV=development of the e2e compose
	upMax         = 5 * time.Minute  // images and stand on a cold runner
)

// root is the repository root, found from this source file.
var root = func() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..")
}()

// st is the stand of this process, nil with -short.
var st *stand

// stand is the running server, the local repository and alice's session.
type stand struct {
	port    string // on the host, on the loopback of every machine and in WERBOT_WEB_URL
	port2   string // the same for the second server (second.go)
	repo    string // dist/repo, mounted into every machine
	api     api
	aliceID string
	other   second // the second server, started by the first test that asks
}

// api is the set of Connect clients the tests use, on alice's session.
type api struct {
	Auth      werbotv1connect.AuthServiceClient
	Gateways  werbotv1connect.GatewayServiceClient
	Enroll    werbotv1connect.GatewayEnrollServiceClient
	Hosts     werbotv1connect.HostServiceClient
	Resources werbotv1connect.ResourceServiceClient
	Access    werbotv1connect.AccessServiceClient
	OAuth     werbotv1connect.OAuthConsentServiceClient
}

// cookieTransport sends the session cookie; the development cookie is not Secure.
type cookieTransport struct{ cookie string }

func (c cookieTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if c.cookie != "" {
		r = r.Clone(r.Context())
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: c.cookie}) //nolint:gosec // a request cookie of the plain-http development stand
	}
	return http.DefaultTransport.RoundTrip(r)
}

func newAPI(base, cookie string) api {
	hc := &http.Client{Transport: cookieTransport{cookie}, Timeout: 30 * time.Second}
	return api{
		Auth: werbotv1connect.NewAuthServiceClient(hc, base), Gateways: werbotv1connect.NewGatewayServiceClient(hc, base),
		Enroll: werbotv1connect.NewGatewayEnrollServiceClient(hc, base), Hosts: werbotv1connect.NewHostServiceClient(hc, base),
		Resources: werbotv1connect.NewResourceServiceClient(hc, base), Access: werbotv1connect.NewAccessServiceClient(hc, base),
		OAuth: werbotv1connect.NewOAuthConsentServiceClient(hc, base),
	}
}

// url is WERBOT_WEB_URL of the stand.
func (s *stand) url() string { return "http://127.0.0.1:" + s.port }

var durationHour = durationpb.New(time.Hour)

// The repository mounted into the machines and its key: the server carries the key of pkg.werbot.com, which did
// not sign it, so every install names the key of the test repository (--repo-key).
const (
	repoURL = "file:///srv/werbot-repo"
	repoKey = "/srv/werbot-repo/gpg.key"
)

// dockerCmd is docker with args; stdin may be nil.
func dockerCmd(ctx context.Context, stdin []byte, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...) //nolint:gosec // fixed binary, arguments from the harness
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	return cmd
}

// docker runs docker. The output is stdout and stderr together: for a message, never for a value that is compared or parsed.
func docker(ctx context.Context, stdin []byte, args ...string) (string, error) {
	out, err := dockerCmd(ctx, stdin, args...).CombinedOutput()
	return string(out), err
}

// split runs cmd and returns its stdout and its stderr apart: stderr (a notice of the tool, a warning of the
// system) must never get into a value that a test compares or parses.
func split(cmd *exec.Cmd) (stdout, stderr string, err error) {
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	return o.String(), e.String(), err
}

// composeCmd is docker compose on the stand project.
func (s *stand) composeCmd(ctx context.Context, args ...string) *exec.Cmd {
	full := append([]string{"compose", "-p", project,
		"-f", filepath.Join(root, "deploy", "e2e", "docker-compose.yaml"),
		"-f", filepath.Join(root, "test", "install", "docker-compose.override.yaml")}, args...)
	cmd := exec.CommandContext(ctx, "docker", full...) //nolint:gosec // fixed binary, arguments from the harness
	cmd.Env = append(os.Environ(), "INSTALL_PORT="+s.port, "INSTALL_PORT2="+s.port2)
	return cmd
}

// compose runs docker compose on the stand project; the output (both streams) is for messages.
func (s *stand) compose(ctx context.Context, args ...string) (string, error) {
	out, err := s.composeCmd(ctx, args...).CombinedOutput()
	return string(out), err
}

// pullImages pulls what the images of the machines are built from, the image of
// TestInstallUnsupportedDistro and those of the stand.
func pullImages(ctx context.Context, s *stand) error {
	if err := imagepull.Run(ctx, nil, debian.base, ubuntu.base, filepath.Join(root, "test", "install", "Dockerfile.rocky"), alpineImage); err != nil {
		return err
	}
	cmd := s.composeCmd(ctx, "pull", "postgres", "postgres2")
	return imagepull.Run(ctx, cmd.Env, cmd.Args...)
}

// up builds the three images (once; the layers stay cached), starts the stand and signs alice in.
func up(ctx context.Context) (*stand, error) {
	repo := os.Getenv("INSTALL_REPO")
	if repo == "" {
		repo = filepath.Join(root, "dist", "repo")
	}
	if _, err := os.Stat(filepath.Join(repo, "gpg.key")); err != nil { //nolint:gosec // INSTALL_REPO is a setting of the test run
		return nil, fmt.Errorf("no package repository in %s (INSTALL_REPO): run make packages pkg-repo-local first", repo)
	}
	port, port2, err := freePorts()
	if err != nil {
		return nil, err
	}
	s := &stand{port: port, port2: port2, repo: repo}
	if err := pullImages(ctx, s); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, upMax)
	defer cancel()
	var wg sync.WaitGroup
	errs := make([]error, len(distros))
	for i, d := range distros {
		wg.Go(func() { errs[i] = d.build(ctx) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	_ = s.down() // what an earlier run left: its database would hold its pools
	// s comes back with an error too: the caller decides what happens to the containers compose started
	if out, err := s.compose(ctx, "up", "-d", "--wait", "postgres", "server"); err != nil {
		return s, fmt.Errorf("compose up: %w\n%s\n%s", err, out, s.serverLog())
	}
	if err := s.setup(ctx); err != nil {
		return s, fmt.Errorf("%w\n%s", err, s.serverLog())
	}
	return s, nil
}

// serverLog is the end of the server's log, with a context of its own: the one of the failed step may be what ran out.
func (s *stand) serverLog() string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	logs, _ := s.compose(ctx, "logs", "--no-color", "--tail", "40", "server")
	return logs
}

// setup runs the first-run setup as alice and keeps her session. A setup that finished while its answer
// was lost shows as "already completed" on the next call: alice then signs in.
func (s *stand) setup(ctx context.Context) error {
	anon := newAPI(s.url(), "")
	var header http.Header
	err := retry(ctx, 30*time.Second, func() error {
		res, err := anon.Auth.Setup(ctx, connect.NewRequest(&werbotv1.SetupRequest{
			Email: aliceEmail, Login: "alice", Name: "Alice", Password: alicePassword, OrganizationName: "Install",
		}))
		if connect.CodeOf(err) == connect.CodeFailedPrecondition {
			var in *connect.Response[werbotv1.LoginResponse]
			if in, err = anon.Auth.Login(ctx, connect.NewRequest(&werbotv1.LoginRequest{Email: aliceEmail, Password: alicePassword})); err == nil {
				header = in.Header()
			}
			return err
		}
		if err == nil {
			header = res.Header()
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("setup: %w", err)
	}
	for _, line := range header.Values("Set-Cookie") {
		if c, err := http.ParseSetCookie(line); err == nil && c.Name == sessionCookie {
			s.api = newAPI(s.url(), c.Value)
			me, err := s.api.Auth.GetSession(ctx, connect.NewRequest(&werbotv1.GetSessionRequest{}))
			if err != nil {
				return err
			}
			s.aliceID = me.Msg.GetUser().GetId()
			return nil
		}
	}
	return errors.New("setup: no session cookie")
}

// down removes the stand with its volumes and every machine, with the exit code kept for the caller.
func (s *stand) down() error {
	ctx := context.Background()
	rmMachines(ctx)
	out, err := s.compose(ctx, "down", "-v", "--remove-orphans")
	if err != nil {
		return fmt.Errorf("compose down: %w\n%s", err, out)
	}
	return nil
}

// rmMachines removes every machine container, also those a killed run left.
func rmMachines(ctx context.Context) {
	ids, _, _ := split(dockerCmd(ctx, nil, "ps", "-aq", "--filter", "name=^"+machinePrefix))
	if f := strings.Fields(ids); len(f) > 0 {
		_, _ = docker(ctx, nil, append([]string{"rm", "-f", "-v"}, f...)...)
	}
}

// psql runs query in the stand database and returns its unaligned output.
func (s *stand) psql(t testing.TB, query string) string {
	t.Helper()
	out, stderr, err := split(s.composeCmd(context.Background(), "exec", "-T", "postgres", "psql", "-U", "werbot", "-d", "werbot", "-AtX", "-v", "ON_ERROR_STOP=1", "-c", query))
	require.NoError(t, err, stderr)
	return strings.TrimSpace(out)
}

// retry calls fn every 500 ms until it returns nil or d passes; then it returns its last error.
func retry(ctx context.Context, d time.Duration, fn func() error) error {
	deadline := time.Now().Add(d)
	for {
		err := fn()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("after %s: %w", d, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// within fails the test with the last error of fn when it does not return nil within d.
func within(t testing.TB, d time.Duration, what string, fn func() error) {
	t.Helper()
	require.NoError(t, retry(context.Background(), d, fn), what)
}
