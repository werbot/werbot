package app

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/types/known/anypb"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/gateway/sshtest"
	"github.com/werbot/werbot/internal/hostagent"
)

var errNoCommand = errors.New("exit status 127")

// newHostEnv is a host for hostagent in a temp dir: an sshd_config, the
// ed25519 host key and a fake Run (sshd accepts every config and serves the
// ed25519 key; no systemd, no FQDN). It never touches the real system.
func newHostEnv(t *testing.T) (hostagent.Env, gossh.Signer) {
	t.Helper()
	key, signer := pemKey(t)
	env := hostagent.Env{Root: t.TempDir(), Out: &syncBuffer{},
		Hostname: func() (string, error) { return "web-1", nil }, Addrs: func() ([]net.Addr, error) { return nil, nil },
		Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			switch strings.Join(append([]string{name}, args...), " ") {
			case "sshd -T -f " + hostagent.DefaultSSHDConfig:
				return []byte("trustedusercakeys none\nhostkey " + hostagent.HostKeyPath + "\n"), nil
			case "systemctl --version", "hostname -f":
				return nil, errNoCommand
			}
			return nil, nil
		}}
	writeHostFile(t, env, hostagent.HostKeyPath, key, 0o600)
	writeHostFile(t, env, hostagent.DefaultSSHDConfig, []byte("Port 22\n"), 0o644)
	return env, signer
}

// pemKey is a new ed25519 private key in OpenSSH PEM and its signer.
func pemKey(t *testing.T) ([]byte, gossh.Signer) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := gossh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	signer, err := gossh.NewSignerFromKey(priv)
	require.NoError(t, err)
	return pem.EncodeToMemory(block), signer
}

func writeHostFile(t *testing.T, env hostagent.Env, path string, data []byte, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(env.Root, path)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
	require.NoError(t, os.WriteFile(p, data, mode))
}

// readHostFile reads a file hostagent wrote under hostagent.Dir.
func readHostFile(t *testing.T, env hostagent.Env, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(env.Root, hostagent.Dir, name)) //nolint:gosec // test temp dir
	require.NoError(t, err)
	return b
}

// caHost is a host enrolled with hostagent and served by a CA target that
// uses the files enroll wrote, as sshd does after a reload.
type caHost struct {
	env      hostagent.Env
	key      gossh.Signer // the host key
	id       uuid.UUID    // ssh_host id
	resource uuid.UUID
	name     string
	target   *sshtest.Target
	hosts    werbotv1connect.HostServiceClient // alice's
	cas      werbotv1connect.CAServiceClient   // alice's
}

// enrollHost creates a join token as alice and runs werbot host enroll
// --principal 127.0.0.1 --register --name name --login alice --pool gw on a
// fresh host. It starts a CA target from the written files, points the
// registered resource at the target's port (agentLogin set) and binds it to
// alice, then waits until alice runs a command on it through the gateway.
func (s *stack) enrollHost(t *testing.T, name, agentLogin string) *caHost {
	t.Helper()
	ctx, hc := context.Background(), s.aliceHTTP(t)
	h := &caHost{name: name, hosts: werbotv1connect.NewHostServiceClient(hc, s.url), cas: werbotv1connect.NewCAServiceClient(hc, s.url)}
	tok, err := h.hosts.CreateJoinToken(ctx, connect.NewRequest(&werbotv1.HostServiceCreateJoinTokenRequest{Name: "e2e-" + name}))
	require.NoError(t, err)
	h.env, h.key = newHostEnv(t)
	require.NoError(t, hostagent.Enroll(ctx, h.env, hostagent.EnrollOptions{Server: s.url, Token: strings.NewReader(tok.Msg.GetToken()),
		Principals: []string{"127.0.0.1"}, Register: &hostagent.Register{Name: name, Login: "alice", PoolID: s.gatewayID.String()}}))
	var st hostagent.State
	require.NoError(t, json.Unmarshal(readHostFile(t, h.env, "host.json"), &st))
	h.id = uuid.MustParse(st.HostID)
	cert, cas := h.files(t)
	h.target = sshtest.StartCATarget(t, h.key, cert, cas)

	require.NoError(t, s.pool.QueryRow(ctx, "SELECT id FROM resource WHERE name = $1", name).Scan(&h.resource))
	host, port := hostPort(t, h.target.Addr)
	cfg, err := anypb.New(&sshv1.Config{Host: host, Port: port, Login: "alice", HostCertRequired: true, AgentLogin: agentLogin})
	require.NoError(t, err)
	_, err = s.api.res.UpdateResource(ctx, connect.NewRequest(&werbotv1.UpdateResourceRequest{Id: h.resource.String(), Name: name, Config: cfg}))
	require.NoError(t, err)
	_, err = s.api.acc.CreateBinding(ctx, connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "user", SubjectId: s.alice, ResourceId: h.resource.String()}))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return s.echo(t, h) == "hi\n" }, settle, 100*time.Millisecond)
	return h
}

// files are the host certificate and the target CA keys hostagent installed.
func (h *caHost) files(t *testing.T) (*gossh.Certificate, []gossh.PublicKey) {
	t.Helper()
	k, _, _, _, err := gossh.ParseAuthorizedKey(readHostFile(t, h.env, "ssh_host_ed25519_key-cert.pub"))
	require.NoError(t, err)
	cert, ok := k.(*gossh.Certificate)
	require.True(t, ok, "the host certificate file holds a certificate")
	var cas []gossh.PublicKey
	for line := range strings.Lines(string(readHostFile(t, h.env, "target_ca.pub"))) {
		ca, _, _, _, err := gossh.ParseAuthorizedKey([]byte(line))
		require.NoError(t, err)
		cas = append(cas, ca)
	}
	return cert, cas
}

// reload makes the target use the installed files, as systemctl reload sshd.
func (h *caHost) reload(t *testing.T) {
	t.Helper()
	h.target.SetCA(h.files(t))
}

// echo runs "echo hi" as alice on the host's resource through the gateway
// and returns its output (or the connection error).
func (s *stack) echo(t *testing.T, h *caHost) string {
	t.Helper()
	out, _ := s.exec(t, s.gwSSH, "alice+"+h.name, "echo hi")
	return out
}

// lastCert is the last user certificate the target accepted so far; nil
// when none.
func lastCert(tg *sshtest.Target) *gossh.Certificate {
	var last *gossh.Certificate
	for {
		select {
		case c := <-tg.Certs:
			last = c
		default:
			return last
		}
	}
}

// caOf is the CA of purpose from ListCAs as alice.
func (h *caHost) caOf(t *testing.T, purpose string) *werbotv1.OrgCA {
	t.Helper()
	res, err := h.cas.ListCAs(context.Background(), connect.NewRequest(&werbotv1.ListCAsRequest{}))
	require.NoError(t, err)
	for _, ca := range res.Msg.GetCas() {
		if ca.GetPurpose() == purpose {
			return ca
		}
	}
	t.Fatalf("no %s CA", purpose)
	return nil
}
