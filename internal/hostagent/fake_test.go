package hostagent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/sshca"
)

const (
	origConfig = "Port 22\nPermitRootLogin no\n"
	effective  = "port 22\ntrustedusercakeys none\nhostkey /etc/ssh/ssh_host_rsa_key\nhostkey /etc/ssh/ssh_host_ed25519_key\n"
	sshdCheck  = "sshd -t -f /etc/ssh/sshd_config"
	sshdDump   = "sshd -T -f /etc/ssh/sshd_config"
	reloadSSHD = "systemctl reload sshd"
)

var errExit = errors.New("exit status 255")

// reply is one answer of the fake Run.
type reply struct {
	out string
	err error
}

// runner is a fake Env.Run: it records every call and answers from a
// per-command queue, else with the defaults.
type runner struct {
	mu    sync.Mutex
	calls []string
	queue map[string][]reply
}

func (r *runner) run(_ context.Context, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	call := strings.Join(append([]string{name}, args...), " ")
	r.calls = append(r.calls, call)
	if q := r.queue[call]; len(q) > 0 {
		r.queue[call] = q[1:]
		return []byte(q[0].out), q[0].err
	}
	switch call {
	case sshdDump:
		return []byte(effective), nil
	case "hostname -f":
		return []byte("web1.example.com\n"), nil
	}
	return nil, nil
}

// then queues replies for call.
func (r *runner) then(call string, replies ...reply) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queue[call] = append(r.queue[call], replies...)
}

// fakeHosts is the public part of HostService: it signs real host
// certificates for the enrolled key and checks renewal signatures.
type fakeHosts struct {
	werbotv1connect.UnimplementedHostServiceHandler
	mu      sync.Mutex
	ca      ssh.Signer
	hostKey ssh.PublicKey
	certKey ssh.PublicKey // signed instead of hostKey when set
	hostID  uuid.UUID
	targets []string // target CA keys answered
	nonce   []byte
	enrolls []*werbotv1.HostServiceEnrollRequest
	renews  int
	err     error // every call answers err when set
}

func (f *fakeHosts) Enroll(_ context.Context, r *connect.Request[werbotv1.HostServiceEnrollRequest]) (*connect.Response[werbotv1.HostServiceEnrollResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enrolls = append(f.enrolls, r.Msg)
	if f.err != nil {
		return nil, f.err
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(r.Msg.GetHostKeys()[0]))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	var sig ssh.Signature
	payload := sshca.EnrollPayload(r.Msg.GetToken(), r.Msg.GetHostname(), r.Msg.GetPrincipals(), key)
	if ssh.Unmarshal(r.Msg.GetSignature(), &sig) != nil || key.Verify(payload, &sig) != nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("invalid host key signature"))
	}
	f.hostKey = key
	return connect.NewResponse(&werbotv1.HostServiceEnrollResponse{
		HostId: f.hostID.String(), HostCertificates: []string{f.cert(r.Msg.GetPrincipals())},
		TargetCaKeys: f.targets, HostCaKeys: []string{authorized(f.ca.PublicKey())},
	}), nil
}

func (f *fakeHosts) BeginRenew(_ context.Context, r *connect.Request[werbotv1.HostServiceBeginRenewRequest]) (*connect.Response[werbotv1.HostServiceBeginRenewResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if r.Msg.GetHostId() != f.hostID.String() {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("host not found"))
	}
	f.nonce = make([]byte, 32)
	_, _ = rand.Read(f.nonce)
	return connect.NewResponse(&werbotv1.HostServiceBeginRenewResponse{Nonce: f.nonce}), nil
}

func (f *fakeHosts) Renew(_ context.Context, r *connect.Request[werbotv1.HostServiceRenewRequest]) (*connect.Response[werbotv1.HostServiceRenewResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var sig ssh.Signature
	if err := ssh.Unmarshal(r.Msg.GetSignature(), &sig); err != nil || !bytes.Equal(r.Msg.GetNonce(), f.nonce) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("invalid renewal"))
	}
	f.nonce = nil
	if err := f.hostKey.Verify(sshca.RenewPayload(f.hostID, r.Msg.GetNonce()), &sig); err != nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("invalid renewal"))
	}
	if authorized(f.hostKey) != r.Msg.GetHostKey() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("host key changed; run werbot host enroll"))
	}
	f.renews++
	return connect.NewResponse(&werbotv1.HostServiceRenewResponse{
		HostCertificates: []string{f.cert([]string{"web1"})}, TargetCaKeys: f.targets,
		HostCaKeys: []string{authorized(f.ca.PublicKey())},
	}), nil
}

func (f *fakeHosts) cert(principals []string) string {
	key := f.hostKey
	if f.certKey != nil {
		key = f.certKey
	}
	c, err := sshca.SignHost(f.ca, key, principals, 42, time.Now())
	if err != nil {
		panic(err)
	}
	return authorized(c)
}

// agent is a host root in t.TempDir() with sshd_config and an ed25519 host
// key, a fake Run and a fake HostService on a loopback httptest server.
type agent struct {
	env    Env
	root   string
	run    *runner
	hosts  *fakeHosts
	server string
	out    *bytes.Buffer
}

func newAgent(t *testing.T) *agent {
	t.Helper()
	root := t.TempDir()
	writeTest(t, filepath.Join(root, DefaultSSHDConfig), origConfig, 0o640)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	writeTest(t, filepath.Join(root, HostKeyPath), string(pem.EncodeToMemory(block)), 0o600)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	writeTest(t, filepath.Join(root, HostKeyPath+".pub"), authorized(signer.PublicKey())+" root@web1\n", 0o644)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "run/systemd/system"), 0o755)) //nolint:gosec // systemd runs as PID 1

	hosts := &fakeHosts{ca: newSigner(t), hostID: uuid.New(), targets: []string{authorized(newSigner(t).PublicKey())}}
	mux := http.NewServeMux()
	mux.Handle(werbotv1connect.NewHostServiceHandler(hosts))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	a := &agent{root: root, run: &runner{queue: map[string][]reply{}}, hosts: hosts, server: srv.URL, out: &bytes.Buffer{}}
	a.env = Env{
		Root: root, Run: a.run.run, HTTP: srv.Client(), Out: a.out, Executable: "/usr/bin/werbot",
		Hostname: func() (string, error) { return "web1", nil },
		Addrs: func() ([]net.Addr, error) {
			return []net.Addr{ipNet("127.0.0.1"), ipNet("::1"), ipNet("fe80::1"), ipNet("10.0.0.5"), ipNet("2001:db8::5")}, nil
		},
	}
	return a
}

func (a *agent) enroll(t *testing.T, o EnrollOptions) error {
	t.Helper()
	if o.Server == "" {
		o.Server = a.server
	}
	if o.Token == nil {
		o.Token = strings.NewReader("wht_test\n")
	}
	return Enroll(context.Background(), a.env, o)
}

// file returns the bytes of a host path, "" when it does not exist.
func (a *agent) file(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(a.root, p)) //nolint:gosec // a test temp directory
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	require.NoError(t, err)
	return string(b)
}

func (a *agent) mode(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(filepath.Join(a.root, p))
	require.NoError(t, err)
	return fi.Mode().Perm()
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	s, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	return s
}

func authorized(k ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
}

func ipNet(s string) net.Addr { return &net.IPNet{IP: net.ParseIP(s), Mask: net.CIDRMask(64, 128)} }

func writeTest(t *testing.T, p, data string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755)) //nolint:gosec // a test temp directory
	require.NoError(t, os.WriteFile(p, []byte(data), mode))
	require.NoError(t, os.Chmod(p, mode))
}
