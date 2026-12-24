//go:build unix

package app

import (
	"context"
	"log/slog"
	"net"
	"net/url"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	connectorv1 "github.com/werbot/werbot/gen/werbot/connector/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/tunnel"
)

// sshOf gives p an SSH key and returns it with the login of p on resource.
func (s *stack) sshOf(t *testing.T, p supportPerson, resource string) (key gossh.Signer, user string) {
	t.Helper()
	key = newSigner(t)
	var login string
	require.NoError(t, s.sys.QueryRow(t.Context(), `WITH k AS (INSERT INTO user_ssh_key (user_id, name, public_key, fingerprint_sha256)
		VALUES ($1, 'support', $2, $3)) SELECT login FROM users WHERE id = $1`,
		p.user, string(gossh.MarshalAuthorizedKey(key.PublicKey())), gossh.FingerprintSHA256(key.PublicKey())).Scan(&login))
	return key, login + "+" + resource
}

// afterHandshake is an SSH connection to addr that is older than the time in which the
// gateway takes the user of the handshake: each session asks the server who the user is.
func (s *stack) afterHandshake(t *testing.T, addr, user string, key gossh.Signer) *gossh.Client {
	t.Helper()
	c, _, err := s.dial(addr, user, key)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	time.Sleep(2100 * time.Millisecond)
	return c
}

// runs reports whether a command runs on c.
func runs(c *gossh.Client) bool {
	sess, err := c.NewSession()
	if err != nil {
		return false
	}
	defer sess.Close() //nolint:errcheck // closed by the server after exit
	out, err := sess.Output("echo ok")
	return err == nil && string(out) == "ok\n"
}

// forwards reports whether c opens a connection to target (ssh -L).
func forwards(c *gossh.Client, target string) bool {
	nc, err := c.Dial("tcp", target)
	if err != nil {
		return false
	}
	_ = nc.Close()
	return true
}

// sessionsOf counts the sessions of user.
func (s *stack) sessionsOf(t *testing.T, user uuid.UUID) int {
	t.Helper()
	return s.count(t, "SELECT count(*) FROM session WHERE user_id = $1", user)
}

// bindSupport binds p to resource, only to ports when there are any.
func (s *stack) bindSupport(t *testing.T, p supportPerson, resource uuid.UUID, ports ...uint32) {
	t.Helper()
	req := &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: p.user.String(), ResourceId: resource.String()}
	for _, port := range ports {
		req.Ports = append(req.Ports, &connectorv1.PortRange{Port: port})
	}
	_, err := s.api.acc.CreateBinding(t.Context(), connect.NewRequest(req))
	require.NoError(t, err)
}

// TestSupportOnOldSnapshot: a gateway whose snapshot is older than the access, and stays so,
// takes support for a regular member, whom a permit for everybody lets in. The server
// refuses the session: a command, a forward, a web terminal. No session is recorded, and
// each refusal is one event with the mark. A binding to the person opens what it names on the
// same snapshot, and no other port.
func TestSupportOnOldSnapshot(t *testing.T) {
	s := startStack(t)
	s.customPolicy(t, "everybody", "permit (principal, action, resource);")
	bob, _, _ := s.addMember(t, "bob")
	box := s.sshReady(t, "box")
	require.Eventually(t, func() bool { return s.allowed(t, bob, "bob+box") }, settle, 100*time.Millisecond, "a regular member without a binding")

	owner := dbtest.OwnerPool(t, s.pool)
	for _, table := range []string{"membership", "access_binding"} { // no change of these reaches the gateway from now on
		_, err := owner.Exec(t.Context(), "ALTER TABLE "+table+" DISABLE TRIGGER "+table+"_org_changed")
		require.NoError(t, err)
	}
	time.Sleep(4 * tunnel.SnapshotDebounce) // the snapshot that the pinned host key triggers is built
	p := s.support(t)
	key, user := s.sshOf(t, p, "box")
	c := s.afterHandshake(t, s.gwSSH, user, key)
	assert.False(t, runs(c), "a command")
	assert.False(t, forwards(c, s.target.EchoAddr), "a forward")
	w := dialWSAs(t, s.url, p.hc, "/api/terminal?resource=box&cols=100&rows=30")
	w.closeStatus()
	assert.Zero(t, s.sessionsOf(t, p.user))
	assert.Zero(t, s.count(t, "SELECT count(*) FROM audit_event WHERE action = 'session.start' AND data ? 'support_request_id'"))

	_, port := hostPort(t, s.target.EchoAddr)
	s.bindSupport(t, p, box, port)
	assert.True(t, runs(c), "named by a binding, of which the snapshot does not know")
	assert.True(t, forwards(c, s.target.EchoAddr), "the port of the binding")
	assert.False(t, forwards(c, s.target.Addr), "another port on the open connection")
	assert.Equal(t, 2, s.sessionsOf(t, p.user))
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		var all, marked int
		require.NoError(ct, s.sys.QueryRow(t.Context(), `SELECT count(*), count(*) FILTER (WHERE data->>'support_request_id' = $2)
			FROM audit_event WHERE action = 'session.deny' AND actor_user_id = $1 AND data->>'reason' = 'denied'`, p.user, p.request.String()).Scan(&all, &marked))
		assert.Equal(ct, []int{4, 4}, []int{all, marked}, "a command, two forwards, a web terminal")
	}, 40*time.Second, 200*time.Millisecond)
}

// gatewayBehind runs the second gateway instance, whose tunnel goes through the proxy.
func (s *stack) gatewayBehind(t *testing.T) (addr string, link *cutProxy) {
	t.Helper()
	_, _, tunnelURL := instanceIdentity(t, s.gwData)
	u, err := url.Parse(tunnelURL)
	require.NoError(t, err)
	link = startCutProxy(t, u.Host)
	return s.gatewayVia(t, link.addr), link
}

// gatewayVia runs one more gateway instance, whose tunnel goes to tunnelAddr.
func (s *stack) gatewayVia(t *testing.T, tunnelAddr string) (addr string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, runUntilUp(t, func(ctx context.Context, reg *metrics.Registry) error {
		return gateway.Serve(ctx, gateway.Config{ServerURL: s.url, JoinToken: s.token, DataDir: t.TempDir(), Name: "gw-behind", TunnelURL: "https://" + tunnelAddr,
			IdleTimeout: time.Minute, DrainTimeout: time.Second, MaxSessions: 100, Metrics: reg}, ln, slog.New(slog.DiscardHandler))
	}))
	return ln.Addr().String()
}

// TestSupportNeedsServer: the snapshot of the gateway names support in a binding and lets it
// in. Still no session of support starts while the server cannot read the policy, nor when
// the gateway does not reach the server, in both lock modes. A regular member starts one in
// the first case: the server asks the policy for support only.
func TestSupportNeedsServer(t *testing.T) {
	for _, mode := range []string{"best_effort", "strict"} {
		t.Run(mode, func(t *testing.T) {
			s := startStack(t)
			_, err := s.sys.Exec(t.Context(), "UPDATE org_setting SET lock_mode = $1", mode)
			require.NoError(t, err)
			box := s.addResource(t, "box", "ssh")
			p := s.support(t)
			s.bindSupport(t, p, box)
			addr, link := s.gatewayBehind(t)
			key, user := s.sshOf(t, p, "box")
			c, member := s.afterHandshake(t, addr, user, key), s.afterHandshake(t, addr, "alice+box", s.key)
			require.Eventually(t, func() bool { return runs(c) && runs(member) }, settle, 100*time.Millisecond)

			owner := dbtest.OwnerPool(t, s.pool)
			before := s.sessionsOf(t, p.user)
			_, err = owner.Exec(t.Context(), "REVOKE SELECT ON custom_policy FROM werbot_app")
			require.NoError(t, err)
			assert.False(t, runs(c), "the server cannot read the policy")
			assert.True(t, runs(member), "a regular member")
			assert.Equal(t, before, s.sessionsOf(t, p.user))
			_, err = owner.Exec(t.Context(), "GRANT SELECT ON custom_policy TO werbot_app")
			require.NoError(t, err)
			require.True(t, runs(c), "it can again")

			before = s.sessionsOf(t, p.user)
			link.down()
			assert.False(t, runs(c), "at once, on the open connection")
			fresh, _, err := s.dial(addr, user, key)
			if err == nil {
				t.Cleanup(func() { _ = fresh.Close() })
				assert.False(t, runs(fresh), "a new connection")
			}
			time.Sleep(3 * time.Second) // the gateway knows that the link is gone
			assert.False(t, runs(c))
			assert.Equal(t, before, s.sessionsOf(t, p.user))
		})
	}
}
