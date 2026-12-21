package app

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/clientauth"
)

// browser is alice signed in to the web UI with her own cookie jar: the
// browser werbot login sends her to. It approves logins and lists CLI sessions.
type browser struct {
	hc       *http.Client
	consent  werbotv1connect.OAuthConsentServiceClient
	sessions werbotv1connect.CLISessionServiceClient
}

func (s *stack) browser(t *testing.T) browser {
	t.Helper()
	hc, _ := jarClient(t, http.DefaultTransport)
	_, err := werbotv1connect.NewAuthServiceClient(hc, s.url).Login(context.Background(),
		connect.NewRequest(&werbotv1.LoginRequest{Email: "alice@example.com", Password: ownerPassword}))
	require.NoError(t, err)
	return browser{hc: hc, consent: werbotv1connect.NewOAuthConsentServiceClient(hc, s.url),
		sessions: werbotv1connect.NewCLISessionServiceClient(hc, s.url)}
}

// approveLoopback is LoginOptions.OpenBrowser: it opens the authorization
// URL, reads the request id from the redirect to the consent page, approves
// it and follows the callback to the CLI's loopback listener.
func (b browser) approveLoopback(t *testing.T) func(string) error {
	return func(authURL string) error {
		t.Helper()
		noFollow := &http.Client{Jar: b.hc.Jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := noFollow.Get(authURL) //nolint:noctx // test browser
		require.NoError(t, err)
		_ = res.Body.Close()
		loc, err := res.Location()
		require.NoError(t, err, "authorize answers %d", res.StatusCode)
		require.Equal(t, "/cli/authorize", loc.Path)
		ok, err := b.consent.ApproveAuthRequest(context.Background(),
			connect.NewRequest(&werbotv1.ApproveAuthRequestRequest{Id: loc.Query().Get("id")}))
		require.NoError(t, err)
		res, err = b.hc.Get(ok.Msg.GetRedirectUrl()) //nolint:noctx // test browser; ends at the loopback listener
		require.NoError(t, err)
		return res.Body.Close()
	}
}

var userCode = regexp.MustCompile(`enter code (\S+)`)

// cliLogin runs werbot login as alice against the stack's server, with the
// device flow (approved from the code the CLI prints) or the loopback flow.
func (s *stack) cliLogin(t *testing.T, device bool) (home string, p *clientauth.Profile) {
	t.Helper()
	ctx, b, home := context.Background(), s.browser(t), t.TempDir()
	if !device {
		p, err := clientauth.Login(ctx, home, s.url, clientauth.LoginOptions{OpenBrowser: b.approveLoopback(t)})
		require.NoError(t, err)
		return home, p
	}
	var out syncBuffer
	type result struct {
		p   *clientauth.Profile
		err error
	}
	done := make(chan result, 1)
	go func() {
		p, err := clientauth.Login(t.Context(), home, s.url, clientauth.LoginOptions{Device: true, Out: &out})
		done <- result{p, err}
	}()
	require.Eventually(t, func() bool { return userCode.MatchString(out.String()) }, 10*time.Second, 10*time.Millisecond)
	_, err := b.consent.ApproveDeviceCode(ctx, connect.NewRequest(&werbotv1.ApproveDeviceCodeRequest{
		UserCode: userCode.FindStringSubmatch(out.String())[1]}))
	require.NoError(t, err)
	select {
	case r := <-done: // the first poll ran before the approval: one 5s interval
		require.NoError(t, r.err)
		return home, r.p
	case <-time.After(30 * time.Second):
		t.Fatal("device login did not finish within 30s")
		return "", nil
	}
}

// setSSHAddress points the pool "gw" at the gateway's SSH listener, as an admin does.
func (s *stack) setSSHAddress(t *testing.T) {
	t.Helper()
	_, err := s.api.gws.UpdateGateway(context.Background(), connect.NewRequest(&werbotv1.UpdateGatewayRequest{
		Id: s.gatewayID.String(), SshAddress: s.gwSSH}))
	require.NoError(t, err)
}

// certExec runs cmd on resource srv as alice with the profile's key and
// certificate; a connection failure is returned as is.
func (s *stack) certExec(t *testing.T, home string, p *clientauth.Profile, cmd string) (string, error) {
	t.Helper()
	signer, err := p.Signer(context.Background(), home)
	require.NoError(t, err)
	c, _, err := s.dial(s.gwSSH, "alice+srv", signer)
	if err != nil {
		return "", err
	}
	defer c.Close() //nolint:errcheck // test client
	return run(c, cmd)
}

// run runs cmd in a new session of c and returns its stdout.
func run(c *gossh.Client, cmd string) (string, error) {
	sess, err := c.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close() //nolint:errcheck // closed by the server after exit
	b, err := sess.Output(cmd)
	return string(b), err
}

// openSSH is the system's ssh with a config that werbot ssh-config printed.
type openSSH struct{ config, dest string }

// run runs "echo hi" on srv and returns the output, stderr included.
func (o openSSH) run(t *testing.T) (string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ssh_config")
	require.NoError(t, os.WriteFile(path, []byte(o.config), 0o600))
	out, err := exec.CommandContext(t.Context(), "ssh", "-F", path, "-o", "BatchMode=yes", o.dest, "echo", "hi").CombinedOutput() //nolint:gosec // test temp config and loopback host
	return string(out), err
}

// openSSHWorks runs "echo hi" on srv with the profile of home, through the
// config of werbot ssh-config, which it returns, and through werbot ssh.
func (s *stack) openSSHWorks(t *testing.T, home string) openSSH {
	t.Helper()
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh is not in PATH")
	}
	self, err := os.Executable()
	require.NoError(t, err)
	bin := t.TempDir()
	require.NoError(t, os.Symlink(self, filepath.Join(bin, "werbot")))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WERBOT_HOME", home) // ssh hands it to its ProxyCommand
	host, _, err := net.SplitHostPort(strings.TrimPrefix(s.url, "http://"))
	require.NoError(t, err)

	var cfg, stdout bytes.Buffer
	getenv := env(map[string]string{"WERBOT_HOME": home})
	require.NoError(t, cli.Run(t.Context(), []string{"ssh-config"}, getenv, &cfg))
	c := openSSH{config: cfg.String(), dest: "srv." + host}
	out, err := c.run(t)
	require.NoError(t, err, "%s\nconfig:\n%s", out, c.config)
	assert.Equal(t, "hi\n", out)

	require.NoError(t, cli.Run(t.Context(), []string{"ssh", "srv", "--", "echo", "hi"}, getenv, &stdout))
	assert.Equal(t, "hi\n", stdout.String())
	return c
}
