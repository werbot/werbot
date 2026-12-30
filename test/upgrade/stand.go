//go:build upgrade

// Package upgrade is the upgrade stand of stage 26: the production compose of
// deploy/docker-compose.yaml with docker-compose.override.yaml (project
// werbot-upgrade). It starts on the last beta (UPGRADE_FROM), is seeded
// through the API, then follows docs/upgrading.md to the release candidate
// (ghcr.io/werbot/werbot:candidate, built by make e2e-upgrade) and back.
package upgrade

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// Stand values; every secret is a throwaway test-only value.
const (
	project          = "werbot-upgrade"
	candidate        = "candidate"                                    // image tag of the release candidate
	postgresPassword = "upgrade-db-password"                          // test-only
	secretKey        = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=" //nolint:gosec // test-only WERBOT_SECRET_KEY
	alicePassword    = "upgrade-password-42"                          //nolint:gosec // test-only
	targetPassword   = "upgrade-target"                               // test-only, USER_PASSWORD of sshtarget
	sessionCookie    = "__Host-werbot_session"                        // WERBOT_ENV=production (the compose default)
	uploadDrain      = 90 * time.Second                               // recording upload: spool backoff + flush + margin (cluster.UploadDrain)
	startMax         = 2 * time.Minute                                // gateway reconnect and snapshot after a server start
)

// root is the repository root, found from this source file.
var root = func() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..")
}()

// stand drives the compose project. env holds WERBOT_VERSION, GATEWAY_VERSION,
// JOIN_TOKEN and, once setKeys ran, the installation keys (before: secretKey); files are compose files of this directory that a test adds;
// TestUpgradeFromBeta leaves its backup (dump, under tmp) and seed for
// TestUpgradeRestoreBackupToBeta.
type stand struct {
	env   map[string]string
	files []string
	tmp   string
	dump  string
	seed  *seed
}

// compose runs docker compose on the stand with stdin and stdout attached
// (nil: none, output in the error); stderr goes into the error.
func (s *stand) compose(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error {
	full := []string{"compose", "-p", project, "-f", filepath.Join(root, "deploy", "docker-compose.yaml")}
	for _, f := range append([]string{"docker-compose.override.yaml"}, s.files...) {
		full = append(full, "-f", filepath.Join(root, "test", "upgrade", f))
	}
	cmd := exec.CommandContext(ctx, "docker", append(full, args...)...) //nolint:gosec // fixed binary, arguments from the harness
	cmd.Env = append(os.Environ(), "POSTGRES_PASSWORD="+postgresPassword, "WERBOT_SECRET_KEY="+secretKey)
	for k, v := range s.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var out strings.Builder
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, &out
	if stdout == nil {
		cmd.Stdout = &out
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker compose %s: %w\n%s", strings.Join(args, " "), err, out.String())
	}
	return nil
}

// run is compose without stdin and stdout; it fails the test on error.
func (s *stand) run(t testing.TB, args ...string) {
	t.Helper()
	require.NoError(t, s.compose(context.Background(), nil, nil, args...))
}

// psql runs query in the stand database through compose exec and returns its unaligned output.
func (s *stand) psql(t testing.TB, query string) string {
	t.Helper()
	var out strings.Builder
	require.NoError(t, s.compose(context.Background(), nil, &out,
		"exec", "-T", "postgres", "psql", "-U", "werbot", "-d", "werbot", "-AtX", "-v", "ON_ERROR_STOP=1", "-c", query))
	return strings.TrimSpace(out.String())
}

// addr is the published loopback address of a container port.
func (s *stand) addr(t testing.TB, service string, port int) string {
	t.Helper()
	var out strings.Builder
	require.NoError(t, s.compose(context.Background(), nil, &out, "port", service, fmt.Sprint(port)))
	return strings.TrimSpace(out.String())
}

// api is the set of Connect clients the tests use, on one session.
type api struct {
	Auth      werbotv1connect.AuthServiceClient
	Members   werbotv1connect.MemberServiceClient
	SSHKeys   werbotv1connect.SSHKeyServiceClient
	Gateways  werbotv1connect.GatewayServiceClient
	Resources werbotv1connect.ResourceServiceClient
	Access    werbotv1connect.AccessServiceClient
	Requests  werbotv1connect.AccessRequestServiceClient
	Approvals werbotv1connect.ApprovalPolicyServiceClient
	Policy    werbotv1connect.PolicyServiceClient
	Locks     werbotv1connect.LockServiceClient
	IDPs      werbotv1connect.IdentityProviderServiceClient
	Agents    werbotv1connect.AgentServiceClient
	Sessions  werbotv1connect.SessionServiceClient
	Audit     werbotv1connect.AuditServiceClient
	System    werbotv1connect.SystemServiceClient
	MFA       werbotv1connect.MFAServiceClient
	Settings  werbotv1connect.SettingsServiceClient
	CAs       werbotv1connect.CAServiceClient
	Stores    werbotv1connect.SecretStoreServiceClient
	Sinks     werbotv1connect.AuditSinkServiceClient
	MCP       werbotv1connect.MCPUpstreamServiceClient
}

// cookieTransport sends the session cookie: the production cookie is Secure,
// so a cookie jar would not send it over the stand's plain http.
type cookieTransport struct{ cookie string }

func (c cookieTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if c.cookie != "" {
		r = r.Clone(r.Context())
		r.Header.Set("Cookie", sessionCookie+"="+c.cookie)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// api is apiOn the server.
func (s *stand) api(t testing.TB, cookie string) api {
	t.Helper()
	return s.apiOn(t, "werbot", cookie)
}

// apiOn builds the clients on the published API port of service with cookie ("" for none).
func (s *stand) apiOn(t testing.TB, service, cookie string) api {
	t.Helper()
	hc := &http.Client{Transport: cookieTransport{cookie}, Timeout: 30 * time.Second}
	base := "http://" + s.addr(t, service, 8080)
	return api{
		Auth: werbotv1connect.NewAuthServiceClient(hc, base), Members: werbotv1connect.NewMemberServiceClient(hc, base),
		SSHKeys: werbotv1connect.NewSSHKeyServiceClient(hc, base), Gateways: werbotv1connect.NewGatewayServiceClient(hc, base),
		Resources: werbotv1connect.NewResourceServiceClient(hc, base), Access: werbotv1connect.NewAccessServiceClient(hc, base),
		Requests: werbotv1connect.NewAccessRequestServiceClient(hc, base), Approvals: werbotv1connect.NewApprovalPolicyServiceClient(hc, base),
		Policy: werbotv1connect.NewPolicyServiceClient(hc, base), Locks: werbotv1connect.NewLockServiceClient(hc, base),
		IDPs: werbotv1connect.NewIdentityProviderServiceClient(hc, base), Agents: werbotv1connect.NewAgentServiceClient(hc, base),
		Sessions: werbotv1connect.NewSessionServiceClient(hc, base), Audit: werbotv1connect.NewAuditServiceClient(hc, base),
		System: werbotv1connect.NewSystemServiceClient(hc, base), MFA: werbotv1connect.NewMFAServiceClient(hc, base),
		Settings: werbotv1connect.NewSettingsServiceClient(hc, base), CAs: werbotv1connect.NewCAServiceClient(hc, base),
		Stores: werbotv1connect.NewSecretStoreServiceClient(hc, base),
		Sinks:  werbotv1connect.NewAuditSinkServiceClient(hc, base), MCP: werbotv1connect.NewMCPUpstreamServiceClient(hc, base),
	}
}

// login signs email in with password and returns the API on that session.
func (s *stand) login(t testing.TB, email, password string) api {
	t.Helper()
	return s.api(t, s.session(t, "werbot", email, password))
}

// session signs email in with password on service and returns the session cookie.
func (s *stand) session(t testing.TB, service, email, password string) string {
	t.Helper()
	res, err := s.apiOn(t, service, "").Auth.Login(context.Background(), connect.NewRequest(&werbotv1.LoginRequest{Email: email, Password: password}))
	require.NoError(t, err, "login of %s", email)
	cookie := cookieOf(res.Header())
	require.NotEmpty(t, cookie, "login of %s set no session", email)
	return cookie
}

// cookieOf returns the session cookie value set by a response, or "".
func cookieOf(h http.Header) (cookie string) {
	for _, line := range h.Values("Set-Cookie") {
		if c, err := http.ParseSetCookie(line); err == nil && c.Name == sessionCookie {
			cookie = c.Value
		}
	}
	return cookie
}

// waitInstance waits until pool has an online instance that reports version.
func waitInstance(t testing.TB, a api, pool, version string) {
	t.Helper()
	require.NoError(t, Poll(startMax, func(ctx context.Context) error {
		res, err := a.Gateways.ListGateways(ctx, connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
		if err != nil {
			return err
		}
		for _, g := range res.Msg.GetGateways() {
			for _, in := range g.GetInstances() {
				if g.GetId() == pool && in.GetOnline() && in.GetVersion() == version {
					return nil
				}
			}
		}
		return fmt.Errorf("pool %s: no online instance of version %q", pool, version)
	}))
}

// dial opens an SSH connection to the pool at addr as user with alice's key.
// The first handshake pins the pool host key; a later different key fails.
func (sd *seed) dial(addr, user string) (*gossh.Client, error) {
	return gossh.Dial("tcp", addr, &gossh.ClientConfig{
		User: user, Auth: []gossh.AuthMethod{gossh.PublicKeys(sd.key)}, Timeout: 10 * time.Second,
		HostKeyCallback: func(_ string, _ net.Addr, key gossh.PublicKey) error {
			if sd.hostKey == nil {
				sd.hostKey = key
			}
			if !bytes.Equal(key.Marshal(), sd.hostKey.Marshal()) {
				return errors.New("pool host key changed")
			}
			return nil
		},
	})
}

// exec runs cmd as user (login+resource) through the gateway at addr with sd's key.
func (sd *seed) exec(addr, user, cmd string) (string, error) {
	c, err := sd.dial(addr, user)
	if err != nil {
		return "", err
	}
	defer c.Close() //nolint:errcheck // the session result decides
	sess, err := c.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close() //nolint:errcheck // Output already closed it
	out, err := sess.Output(cmd)
	return string(out), err
}

// sshID runs `id` as alice on web through the standalone gateway and expects its output.
func (s *stand) sshID(t testing.TB, sd *seed) {
	t.Helper()
	s.sshIDOn(t, sd, "gateway", "alice+web")
}

// sshIDOn runs `id` as user (login+resource) through the gateway of service and expects its output.
func (s *stand) sshIDOn(t testing.TB, sd *seed, service, user string) {
	t.Helper()
	addr := s.addr(t, service, 2222)
	var out string
	require.NoError(t, Poll(startMax, func(context.Context) (err error) {
		out, err = sd.exec(addr, user, "id")
		return err
	}), "%s through %s", user, service)
	require.Contains(t, out, "uid=")
}
