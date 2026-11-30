package inventory_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// fakeHostCA signs host certificates with in-memory target and host CAs of
// generation 1; *identity.Service is the real one. onSign, when set, runs
// once inside the next SignHostCert; barrier, when set, holds every
// SignHostCert until all of its count arrived.
type fakeHostCA struct {
	target, host ssh.Signer
	onSign       func()
	barrier      *sync.WaitGroup
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	s, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	return s
}

func newFakeHostCA(t *testing.T) *fakeHostCA {
	return &fakeHostCA{target: newSigner(t), host: newSigner(t)}
}

func keyLine(pub ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

func (f *fakeHostCA) SignHostCert(_ context.Context, _ uuid.UUID, pub ssh.PublicKey, principals []string, serial uint64) (*ssh.Certificate, int, error) {
	if f.barrier != nil {
		f.barrier.Done()
		f.barrier.Wait()
	}
	if f.onSign != nil {
		f.onSign()
		f.onSign = nil
	}
	c, err := sshca.SignHost(f.host, pub, principals, serial, time.Now())
	return c, 1, err
}

func (f *fakeHostCA) CAKeys(context.Context, uuid.UUID) (target, host []string, err error) {
	return []string{keyLine(f.target.PublicKey())}, []string{keyLine(f.host.PublicKey())}, nil
}

// hostEnv is env plus Hosts over the fake CA and in-memory credentials.
type hostEnv struct {
	env
	hosts *inventory.Hosts
	ca    *fakeHostCA
	creds fakeCreds
}

func setupHosts(t *testing.T) hostEnv {
	t.Helper()
	e := setup(t)
	ca, creds := newFakeHostCA(t), newFakeCreds()
	return hostEnv{env: e, hosts: inventory.NewHosts(e.pool, e.svc, ca, creds, nil, "http://werbot.test"), ca: ca, creds: creds}
}

func (e hostEnv) ownerP() principal.Principal {
	p, _ := principal.From(e.ctx)
	return p
}

func (e hostEnv) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, e.pool.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

// joinToken issues a token of the owner's organization.
func (e hostEnv) joinToken(t *testing.T, labels map[string]string, maxUses int) (inventory.HostJoinToken, string) {
	t.Helper()
	tok, raw, err := e.hosts.CreateJoinToken(e.ctx, e.ownerP(), "ci", labels, 0, maxUses)
	require.NoError(t, err)
	return tok, raw
}

// hostKeys keeps the private half of every host key the tests made, so
// enroll can sign the enroll payload with it.
var hostKeys sync.Map // string(public key wire form) -> ssh.Signer

func hostKey(t *testing.T) ssh.PublicKey {
	s := newSigner(t)
	hostKeys.Store(string(s.PublicKey().Marshal()), s)
	return s.PublicKey()
}

// signEnroll signs the enroll payload of in with s.
func signEnroll(t *testing.T, s ssh.Signer, in inventory.EnrollInput) []byte {
	t.Helper()
	sig, err := s.Sign(rand.Reader, sshca.EnrollPayload(in.Token, in.Hostname, in.Principals, in.HostKey))
	require.NoError(t, err)
	return ssh.Marshal(sig)
}

// enroll signs in with the private half of in.HostKey, when the test made
// one, and enrolls.
func (e hostEnv) enroll(t *testing.T, in inventory.EnrollInput) (inventory.HostEnrollment, error) {
	t.Helper()
	if in.HostKey != nil {
		if s, ok := hostKeys.Load(string(in.HostKey.Marshal())); ok {
			in.Signature = signEnroll(t, s.(ssh.Signer), in)
		}
	}
	return e.hosts.Enroll(context.Background(), in)
}
