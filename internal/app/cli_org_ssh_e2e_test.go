package app

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/clientauth"
)

// secondOrg creates the organization "Second" with alice as its owner, its own
// pool, gateway and ssh resource srv. From here on s.api and s.gwSSH are those of
// the second organization. to runs werbot org switch for home to the
// organization with that id.
func (s *stack) secondOrg(t *testing.T, home string) (second string, to func(org string)) {
	t.Helper()
	ctx, b := t.Context(), s.browser(t)
	made, err := werbotv1connect.NewOrganizationServiceClient(b.hc, s.url).CreateOrganization(ctx,
		connect.NewRequest(&werbotv1.CreateOrganizationRequest{Name: "Second"}))
	require.NoError(t, err)
	browse := func(org string) {
		t.Helper()
		_, err := werbotv1connect.NewAuthServiceClient(b.hc, s.url).SwitchOrganization(ctx, connect.NewRequest(&werbotv1.SwitchOrganizationRequest{OrgId: org}))
		require.NoError(t, err)
	}
	to = func(org string) {
		t.Helper()
		browse(org)
		root := cli.NewRootCommand(cli.Env{Getenv: env(map[string]string{"WERBOT_HOME": home}), Stdout: io.Discard, Stderr: io.Discard, OpenBrowser: b.approveLoopback(t)})
		require.NoError(t, cli.Execute(ctx, root, []string{"org", "switch", org}))
	}
	second = made.Msg.GetOrganization().GetId()
	browse(second)
	s.api.gws, s.api.res = werbotv1connect.NewGatewayServiceClient(b.hc, s.url), werbotv1connect.NewResourceServiceClient(b.hc, s.url)
	s.api.acc = werbotv1connect.NewAccessServiceClient(b.hc, s.url)
	gw, err := s.api.gws.CreateGateway(ctx, connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "gw"}))
	require.NoError(t, err)
	s.gatewayID = uuid.MustParse(gw.Msg.GetGateway().GetId())
	tok, err := s.api.gws.CreateJoinToken(ctx, connect.NewRequest(&werbotv1.CreateJoinTokenRequest{GatewayId: s.gatewayID.String()}))
	require.NoError(t, err)
	s.gwSSH, _, err = s.startGateway(t, tok.Msg.GetToken())
	require.NoError(t, err)
	s.addResource(t, "srv", "ssh")
	return second, to
}

// keepOpen opens a connection of o that other ssh runs can share
// (ControlMaster) and returns the config line that makes them.
func (o openSSH) keepOpen(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cm") // t.TempDir is too long for a socket
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	line := "  ControlPath " + filepath.Join(dir, "s") + "\n"
	cfg := filepath.Join(t.TempDir(), "ssh_config")
	require.NoError(t, os.WriteFile(cfg, []byte(o.config+line), 0o600))
	master := exec.CommandContext(t.Context(), "ssh", "-F", cfg, "-o", "BatchMode=yes", "-N", "-M", o.dest) //nolint:gosec // test temp config and loopback host
	require.NoError(t, master.Start())
	t.Cleanup(func() { _ = master.Process.Kill(); _ = master.Wait() })
	require.Eventually(t, func() bool {
		return exec.CommandContext(t.Context(), "ssh", "-F", cfg, "-O", "check", o.dest).Run() == nil //nolint:gosec // test temp config and loopback host
	}, settle, 50*time.Millisecond)
	return line
}

// Alice is in two organizations of one server that both have the resource srv.
// A printed config belongs to one of them: after a switch it is refused and
// starts nothing in the other organization, and the config of the other one
// works at once, there and back, as the proxy writes known_hosts. An open
// connection that ssh shares has no proxy to check the organization: the
// gateway refuses it, since the switch ended the login behind it.
func TestE2EPrintedConfigStaysInItsOrganization(t *testing.T) {
	s := startStack(t)
	s.addResource(t, "srv", "ssh")
	home, p := s.cliLogin(t, false)
	s.certReady(t, home, p)
	known := filepath.Join(clientauth.Dir(home, p.Server), "known_hosts")
	acme, inAcme := p.OrgID.String(), s.openSSHWorks(t, home)
	share := inAcme.keepOpen(t)
	out, err := openSSH{inAcme.config + share, inAcme.dest}.run(t)
	require.NoError(t, err, out)
	second, to := s.secondOrg(t, home)

	started := func(org string) int { return s.count(t, "SELECT count(*) FROM session WHERE org_id = $1", org) }
	works := func(c openSSH) {
		t.Helper()
		out, err := c.run(t)
		require.NoError(t, err, out)
		assert.Equal(t, "hi\n", out)
	}
	refused := func(c openSSH, org string) {
		t.Helper()
		before := started(acme) + started(second)
		hosts, err := os.ReadFile(known) //nolint:gosec // test temp dir
		require.NoError(t, err)
		out, err := c.run(t)
		require.Error(t, err)
		assert.Contains(t, out, "this connection belongs to organization "+org+" of "+s.url)
		assert.Equal(t, before, started(acme)+started(second))
		after, err := os.ReadFile(known) //nolint:gosec // test temp dir
		require.NoError(t, err)
		assert.Equal(t, string(hosts), string(after))
	}

	to(second)
	refused(inAcme, acme)
	p, err = clientauth.Current(home, env(nil))
	require.NoError(t, err)
	s.certReady(t, home, p)
	inSecond := s.openSSHWorks(t, home)
	assert.Equal(t, inAcme.dest, inSecond.dest)
	refused(inAcme, acme)

	before := started(second)
	require.Positive(t, before)
	require.Eventually(t, func() bool { // the gateway trusts a new connection for 2s
		out, err := openSSH{inSecond.config + share, inSecond.dest}.run(t)
		return err != nil && out == "Access denied\r\n"
	}, settle, 200*time.Millisecond)
	assert.Equal(t, before, started(second), "the shared connection is one to the first organization")

	to(acme)
	works(inAcme)
	refused(inSecond, second)
	to(second)
	works(inSecond)
	refused(inAcme, acme)
}
