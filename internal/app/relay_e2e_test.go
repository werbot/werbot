package app

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connectcli"
)

// forwardedIP is the address the test's HTTP client gives out as its own through
// a proxy the server trusts.
const forwardedIP = "203.0.113.7"

// forwardedFor sends forwardedIP as X-Forwarded-For with every request.
type forwardedFor struct{ next http.RoundTripper }

func (f forwardedFor) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Forwarded-For", forwardedIP)
	return f.next.RoundTrip(r)
}

// relayCLI is alice's CLI login to a pool that has the relay alone: no SSH
// address, no WebSocket URL. It dials through connectcli, as werbot ssh does.
type relayCLI struct {
	ep     connectcli.Endpoint
	signer gossh.Signer
	check  gossh.HostKeyCallback // the pool's host key under name
	name   string                // the name known_hosts holds it under: werbot-relay-<pool id>
}

func (s *stack) newRelayCLI(t *testing.T) *relayCLI {
	t.Helper()
	home, p := s.cliLogin(t, false)
	list, err := werbotv1connect.NewResourceServiceClient(p.HTTPClient(), p.Server).
		ListAccessibleResources(t.Context(), connect.NewRequest(&werbotv1.ListAccessibleResourcesRequest{}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetResources(), 1)
	r := list.Msg.GetResources()[0]
	require.Empty(t, r.GetSshAddress())
	require.Empty(t, r.GetWsUrl())
	require.NotEmpty(t, r.GetRelayUrl())
	host, _, _, _, err := gossh.ParseAuthorizedKey([]byte(r.GetHostKey()))
	require.NoError(t, err)
	signer, err := p.Signer(t.Context(), home)
	require.NoError(t, err)
	hc := p.HTTPClient()
	hc.Transport = forwardedFor{hc.Transport}
	c := &relayCLI{ep: connectcli.Endpoint{RelayURL: r.GetRelayUrl(), HTTPClient: connectcli.RelayClient(p.Server, hc)}, signer: signer,
		name: "werbot-relay-" + s.gatewayID.String()}
	c.check = c.known(t, host)
	return c
}

// known is the check of the pool's host key: host under c.name, as known_hosts holds it.
func (c *relayCLI) known(t *testing.T, host gossh.PublicKey) gossh.HostKeyCallback {
	t.Helper()
	path := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, os.WriteFile(path, []byte(knownhosts.Line([]string{c.name}, host)+"\n"), 0o600))
	check, err := knownhosts.New(path)
	require.NoError(t, err)
	return check
}

// dial logs in to alice+srv over the relay and checks the host key with check.
func (c *relayCLI) dial(check gossh.HostKeyCallback) (*gossh.Client, error) {
	return connectcli.DialSSH(context.Background(), c.ep, &gossh.ClientConfig{User: "alice+srv", Auth: []gossh.AuthMethod{gossh.PublicKeys(c.signer)}, HostKeyCallback: check})
}

// exec runs "echo hi" in a new connection over the relay, as the pool's key.
func (c *relayCLI) exec() (string, error) {
	client, err := c.dial(c.check)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()
	return run(client, "echo hi")
}

// openConsole opens a PTY shell on c, which closes with the test.
func openConsole(t *testing.T, c *gossh.Client) *consoleClient {
	t.Helper()
	sess, err := c.NewSession()
	require.NoError(t, err)
	require.NoError(t, sess.RequestPty("xterm", 40, 120, gossh.TerminalModes{}))
	stdin, err := sess.StdinPipe()
	require.NoError(t, err)
	cc := &consoleClient{t: t, sess: sess, stdin: stdin, out: &syncBuffer{}}
	sess.Stdout, sess.Stderr = cc.out, cc.out
	require.NoError(t, sess.Shell())
	t.Cleanup(func() { _ = sess.Close() })
	return cc
}

// echoes types word and waits for the shell to echo it.
func (c *consoleClient) echoes(word string) {
	c.t.Helper()
	c.send(word)
	c.expect(word)
}

// setRelay switches the relay of the stack's pool, as the Gateways page does.
func (s *stack) setRelay(t *testing.T, on bool) {
	t.Helper()
	_, err := s.api.gws.UpdateGateway(t.Context(), connect.NewRequest(&werbotv1.UpdateGatewayRequest{
		Id: s.gatewayID.String(), Relay: proto.Bool(on)}))
	require.NoError(t, err)
}

// secondOrgClient is the HTTP client of alice's CLI login to a second organization.
func (s *stack) secondOrgClient(t *testing.T) *http.Client {
	t.Helper()
	b := s.browser(t)
	made, err := werbotv1connect.NewOrganizationServiceClient(b.hc, s.url).CreateOrganization(t.Context(),
		connect.NewRequest(&werbotv1.CreateOrganizationRequest{Name: "Second"}))
	require.NoError(t, err)
	_, err = werbotv1connect.NewAuthServiceClient(b.hc, s.url).SwitchOrganization(t.Context(),
		connect.NewRequest(&werbotv1.SwitchOrganizationRequest{OrgId: made.Msg.GetOrganization().GetId()}))
	require.NoError(t, err)
	p, err := clientauth.Login(t.Context(), t.TempDir(), s.url, clientauth.LoginOptions{Org: "Second", OpenBrowser: b.approveLoopback(t)})
	require.NoError(t, err)
	return p.HTTPClient()
}

// sessionRows counts the sessions of "echo hi" and, of them, those that came
// over the relay from forwardedIP, and the audit events of session.start that name
// each transport.
func (s *stack) sessionRows(t *testing.T) (all, relayed, auditRelay, auditTCP int) {
	t.Helper()
	all = s.count(t, "SELECT count(*) FROM session WHERE command = 'echo hi'")
	relayed = s.count(t, "SELECT count(*) FROM session WHERE command = 'echo hi' AND transport = 'relay' AND host(client_ip) = $1", forwardedIP)
	return all, relayed, s.auditCount(t, "session.start", "transport", "relay"), s.auditCount(t, "session.start", "transport", "tcp")
}

// An SSH login over the relay alone reaches the target: the session is
// recorded as relayed from the client's address, the host key is checked under
// the pool's name, and the pool's relay answers only the CLI of its own
// organization. Turning it off refuses new connections and leaves open ones.
func TestRelaySSHEndToEnd(t *testing.T) {
	s, _ := startStackEnv(t, func(string) map[string]string { return map[string]string{"WERBOT_TRUSTED_PROXIES": "127.0.0.1/32"} })
	s.addResource(t, "srv", "ssh")
	c := s.newRelayCLI(t)
	pool, hc := s.gatewayID.String(), c.ep.HTTPClient

	require.Eventually(t, func() bool { out, err := c.exec(); return err == nil && out == "hi\n" }, settle, 200*time.Millisecond)
	all, relayed, auditRelay, auditTCP := s.sessionRows(t)
	assert.Positive(t, all)
	assert.Equal(t, all, relayed, "every session came over the relay from the forwarded address")
	assert.Equal(t, all, auditRelay, "session.start names the transport")
	assert.Zero(t, auditTCP)

	_, err := c.dial(c.known(t, newSigner(t).PublicKey()))
	assert.ErrorContains(t, err, "key mismatch", "a host key other than the pool's is refused")

	t.Run("refusals", func(t *testing.T) {
		tickets := func() int { return s.count(t, "SELECT count(*) FROM stream_ticket WHERE mode = 'relay'") }
		issued := tickets()
		_, status, body := relayOpen(t, hc, s.url, uuid.NewString(), "")
		require.Equal(t, http.StatusNotFound, status, "an unknown pool")

		second := s.secondOrgClient(t)
		res, err := werbotv1connect.NewResourceServiceClient(second, s.url).ListAccessibleResources(t.Context(), connect.NewRequest(&werbotv1.ListAccessibleResourcesRequest{}))
		require.NoError(t, err, "the second organization's login is good")
		require.Empty(t, res.Msg.GetResources())
		_, status, foreign := relayOpen(t, second, s.url, pool, "")
		assert.Equal(t, http.StatusNotFound, status)
		assert.Equal(t, body, foreign, "a foreign pool answers like an unknown one")

		_, status, _ = relayOpen(t, s.browser(t).hc, s.url, pool, "")
		assert.Equal(t, http.StatusUnauthorized, status, "a cookie session is not a relay login")
		assert.Equal(t, issued, tickets(), "no refusal issued a ticket")
	})

	t.Run("relay off", func(t *testing.T) {
		live, err := c.dial(c.check)
		require.NoError(t, err)
		t.Cleanup(func() { _ = live.Close() })
		k := openConsole(t, live)
		k.echoes("one")

		s.setRelay(t, false)
		_, status, _ := relayOpen(t, hc, s.url, pool, "")
		assert.Equal(t, http.StatusNotFound, status, "a new open")
		_, err = c.exec()
		assert.ErrorContains(t, err, "(404)")
		k.echoes("two") // the open session goes on

		s.setRelay(t, true)
		out, err := c.exec()
		require.NoError(t, err)
		assert.Equal(t, "hi\n", out)
		k.echoes("three")
	})
}
