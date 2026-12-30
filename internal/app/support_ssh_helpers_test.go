//go:build unix

package app

import (
	"net"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// sshClient is an SSH connection of a person to the resource name, whose target is behind
// tap.
type sshClient struct {
	name   string
	tap    *connectortest.Tap
	client *gossh.Client
}

// bindNew creates a resource, for p only.
func (s *stack) bindNew(t *testing.T, p supportPerson, name, typ string, cfg proto.Message, password string) uuid.UUID {
	t.Helper()
	id := s.createResource(t, s.gatewayID, name, typ, cfg, password, false)
	_, err := s.api.acc.CreateBinding(t.Context(), connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "user", SubjectId: p.user.String(), ResourceId: id.String()}))
	require.NoError(t, err)
	return id
}

// bindSSH creates the resource of c on the SSH target of the stack, for p only.
func (s *stack) bindSSH(t *testing.T, p supportPerson, c sshClient) uuid.UUID {
	t.Helper()
	host, port := hostPort(t, c.tap.Addr)
	return s.bindNew(t, p, c.name, "ssh", &sshv1.Config{Host: host, Port: port, Login: "root", PortForwarding: true}, s.target.Password)
}

// sshKeyOf gives p a new SSH key and returns it with their login.
func (s *stack) sshKeyOf(t *testing.T, p supportPerson) (login string, key gossh.Signer) {
	t.Helper()
	key = newSigner(t)
	require.NoError(t, s.sys.QueryRow(t.Context(), `WITH k AS (INSERT INTO user_ssh_key (user_id, name, public_key, fingerprint_sha256)
		VALUES ($1, 'k', $2, $3)) SELECT login FROM users WHERE id = $1`, p.user,
		strings.TrimSpace(string(gossh.MarshalAuthorizedKey(key.PublicKey()))), gossh.FingerprintSHA256(key.PublicKey())).Scan(&login))
	return login, key
}

// dialGateway is a TCP connection to the SSH port of the gateway with a small receive
// buffer, of some segments of the loopback: with a smaller one the kernel delivers what
// waited only by its probes, seconds apart, once the client reads again.
func (s *stack) dialGateway(t *testing.T) net.Conn {
	t.Helper()
	nc, err := net.Dial("tcp", s.gwSSH)
	require.NoError(t, err)
	require.NoError(t, nc.(*net.TCPConn).SetReadBuffer(256<<10))
	return nc
}

// connect logs in to the resource of c over nc.
func (c *sshClient) connect(t *testing.T, nc net.Conn, login string, key gossh.Signer) {
	t.Helper()
	cc, chans, reqs, err := gossh.NewClientConn(nc, "gateway", &gossh.ClientConfig{User: login + "+" + c.name,
		Auth: []gossh.AuthMethod{gossh.PublicKeys(key)}, HostKeyCallback: gossh.InsecureIgnoreHostKey()}) //nolint:gosec // test gateway on loopback
	require.NoError(t, err)
	c.client = gossh.NewClient(cc, chans, reqs)
	t.Cleanup(func() { _ = c.client.Close() })
}
