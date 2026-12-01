package gateway

import (
	"bytes"
	"crypto/rand"
	"errors"
	"net"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// hostCert is a host certificate of a new key signed by ca, valid around now.
func hostCert(t *testing.T, ca gossh.Signer, typ uint32, serial uint64, now time.Time, principals ...string) *gossh.Certificate {
	t.Helper()
	c := &gossh.Certificate{Key: newKey(t).PublicKey(), CertType: typ, Serial: serial, ValidPrincipals: principals,
		ValidAfter: uint64(now.Add(-time.Minute).Unix()), ValidBefore: uint64(now.Add(time.Hour).Unix())} //nolint:gosec // times after 1970
	require.NoError(t, c.SignCert(rand.Reader, ca))
	return c
}

func hostTrust(t *testing.T, serials []uint64, cas ...gossh.Signer) *Policy {
	t.Helper()
	s := &gatewayv1.Snapshot{RevokedHostSerials: serials}
	for _, ca := range cas {
		s.HostCaKeys = append(s.HostCaKeys, authorizedLine(ca.PublicKey()))
	}
	p, err := CompilePolicy(s)
	require.NoError(t, err)
	return p
}

// CompilePolicy reads the host CA keys and the revoked host serials; a key
// that does not parse fails the whole snapshot, so it is not applied.
func TestCompilePolicyHostCA(t *testing.T) {
	ca, other := newKey(t), newKey(t)
	p := hostTrust(t, []uint64{7, 9}, ca)
	now := time.Now()
	check := func(p *Policy, ca gossh.Signer, serial uint64) error {
		return checkHostCert(p, "10.0.0.5:22", hostCert(t, ca, gossh.HostCert, serial, now, "10.0.0.5"), now)
	}
	require.NoError(t, check(p, ca, 8))
	require.Error(t, check(p, other, 8), "a key the snapshot does not list")
	require.Error(t, check(p, ca, 7), "revoked serial")
	require.Error(t, check(p, ca, 9), "revoked serial")

	require.Error(t, check(hostTrust(t, nil), ca, 8), "no host CA: no host certificate passes")

	_, err := CompilePolicy(&gatewayv1.Snapshot{HostCaKeys: []string{authorizedLine(ca.PublicKey()), "ssh-ed25519 garbage"}})
	require.Error(t, err)
}

// checkHostCert takes only a host certificate of a snapshot host CA, for the
// address host as a principal, not revoked, inside its window at now; a bare
// key is ErrHostCertRequired; every refusal is ErrHostKeyMismatch; without a
// snapshot nothing passes.
func TestCheckHostCert(t *testing.T) {
	now := time.Now().Add(72 * time.Hour) // the check takes its clock, not the wall clock
	ca, next, foreign := newKey(t), newKey(t), newKey(t)
	p := hostTrust(t, []uint64{7}, ca, next)
	const addr = "10.0.0.5:22"

	require.NoError(t, checkHostCert(p, addr, hostCert(t, ca, gossh.HostCert, 5, now, "web-1", "10.0.0.5"), now))
	require.NoError(t, checkHostCert(p, addr, hostCert(t, next, gossh.HostCert, 5, now, "10.0.0.5"), now), "the next key while rotating")
	require.NoError(t, checkHostCert(p, "[2001:db8::5]:22", hostCert(t, ca, gossh.HostCert, 5, now, "2001:db8::5"), now), "IPv6 host")
	require.ErrorIs(t, checkHostCert(p, "10.0.0.5", hostCert(t, ca, gossh.HostCert, 5, now, "10.0.0.5"), now), ErrHostKeyMismatch,
		"an address without a port")

	bare := checkHostCert(p, addr, newKey(t).PublicKey(), now)
	require.ErrorIs(t, bare, ErrHostKeyMismatch)
	require.ErrorIs(t, bare, ErrHostCertRequired)
	assert.Contains(t, bare.Error(), "expected a host certificate")

	for name, key := range map[string]gossh.PublicKey{
		"foreign CA":         hostCert(t, foreign, gossh.HostCert, 5, now, "10.0.0.5"),
		"other principal":    hostCert(t, ca, gossh.HostCert, 5, now, "web-1"),
		"revoked serial":     hostCert(t, ca, gossh.HostCert, 7, now, "10.0.0.5"),
		"revoked, next key":  hostCert(t, next, gossh.HostCert, 7, now, "10.0.0.5"),
		"expired":            hostCert(t, ca, gossh.HostCert, 5, now.Add(-2*time.Hour), "10.0.0.5"),
		"not yet valid":      hostCert(t, ca, gossh.HostCert, 5, now.Add(2*time.Hour), "10.0.0.5"),
		"user certificate":   hostCert(t, ca, gossh.UserCert, 5, now, "10.0.0.5"),
		"no host CA trusted": nil,
	} {
		t.Run(name, func(t *testing.T) {
			pol := p
			if key == nil {
				pol, key = hostTrust(t, nil), hostCert(t, ca, gossh.HostCert, 5, now, "10.0.0.5")
			}
			err := checkHostCert(pol, addr, key, now)
			require.ErrorIs(t, err, ErrHostKeyMismatch)
			assert.NotErrorIs(t, err, ErrHostCertRequired)
		})
	}

	require.ErrorIs(t, checkHostCert(nil, addr, hostCert(t, ca, gossh.HostCert, 5, now, "10.0.0.5"), now), ErrNotReady)
}

// Open gives each session closures over this session: SignCert asks the
// control plane for this session id, CheckHostCert reads the snapshot
// current at the call, so a host CA change after Open applies.
func TestPipelineSessionClosures(t *testing.T) {
	e := newPipeEnv(t, 10)
	ctl := &signControl{fakeControl: e.f, cert: []byte("cert")}
	e.p.ctl = ctl
	s := e.open(t, "fake", KindExec)

	pub := newKey(t).PublicKey().Marshal()
	got, err := s.SignCert(t.Context(), "alice", pub)
	require.NoError(t, err)
	assert.Equal(t, []byte("cert"), got)
	require.Len(t, ctl.calls, 1)
	assert.Equal(t, signCall{s.ID, "alice", pub}, ctl.calls[0])

	ca := newKey(t)
	cert := hostCert(t, ca, gossh.HostCert, 5, time.Now(), "10.0.0.5")
	require.ErrorIs(t, s.CheckHostCert("10.0.0.5:22", cert.Marshal()), ErrHostKeyMismatch, "the snapshot at Open trusts no host CA")
	e.f.setPolicy(hostTrust(t, nil, ca))
	require.NoError(t, s.CheckHostCert("10.0.0.5:22", cert.Marshal()))
	e.f.setPolicy(hostTrust(t, []uint64{5}, ca))
	require.ErrorIs(t, s.CheckHostCert("10.0.0.5:22", cert.Marshal()), ErrHostKeyMismatch, "revoked after Open")
	require.ErrorIs(t, s.CheckHostCert("10.0.0.5:22", []byte("garbage")), ErrHostKeyMismatch)
	e.f.setPolicy(nil)
	require.ErrorIs(t, s.CheckHostCert("10.0.0.5:22", cert.Marshal()), ErrNotReady)
}

// A session's CheckHostCert decides a real handshake at host:port: a target
// offering a host certificate of the snapshot's host CA passes, a bare host
// key fails with ErrHostCertRequired.
func TestSessionCheckHostCertHandshake(t *testing.T) {
	e := newPipeEnv(t, 10)
	s := e.open(t, "fake", KindExec)
	hostCA, userCA, hostKey, userKey := newKey(t), newKey(t), newKey(t), newKey(t)
	e.f.setPolicy(hostTrust(t, nil, hostCA))
	now := time.Now()
	sign := func(ca, key gossh.Signer, typ uint32, principal string) *gossh.Certificate {
		c := &gossh.Certificate{Key: key.PublicKey(), CertType: typ, Serial: 7, ValidPrincipals: []string{principal},
			ValidAfter: uint64(now.Add(-time.Minute).Unix()), ValidBefore: uint64(now.Add(time.Hour).Unix())} //nolint:gosec // times after 1970
		require.NoError(t, c.SignCert(rand.Reader, ca))
		return c
	}
	userSigner, err := gossh.NewCertSigner(sign(userCA, userKey, gossh.UserCert, "u"), userKey)
	require.NoError(t, err)
	dial := func(addr string) error {
		c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{User: "u", Auth: []gossh.AuthMethod{gossh.PublicKeys(userSigner)}, Timeout: 5 * time.Second,
			HostKeyCallback: func(a string, _ net.Addr, k gossh.PublicKey) error { return s.CheckHostCert(a, k.Marshal()) }})
		if err == nil {
			_ = c.Close()
		}
		return err
	}

	tg := sshtest.StartCATarget(t, hostKey, sign(hostCA, hostKey, gossh.HostCert, "127.0.0.1"), []gossh.PublicKey{userCA.PublicKey()})
	require.NoError(t, dial(tg.Addr))
	err = dial(sshtest.StartTarget(t, "", nil).Addr)
	require.ErrorIs(t, err, ErrHostKeyMismatch)
	require.ErrorIs(t, err, ErrHostCertRequired)
}

// The client sends the session id, the login and the public key as given,
// and returns the certificate; an answer without one is an error; an
// unavailable server is an error after one call.
func TestGatewaySignTargetCertRPC(t *testing.T) {
	f := &caTunnel{cert: []byte("cert")}
	c := newWriteTunnel(t, f)
	sid := uuid.New()
	pub := newKey(t).PublicKey()
	got, err := c.SignTargetCert(t.Context(), sid, "alice", pub.Marshal())
	require.NoError(t, err)
	assert.Equal(t, []byte("cert"), got)
	assert.Equal(t, sid.String(), f.got.GetSessionId())
	assert.Equal(t, "alice", f.got.GetLogin())
	sent, err := gossh.ParsePublicKey(f.got.GetPublicKey())
	require.NoError(t, err, "the request holds a public key")
	if !bytes.Equal(sent.Marshal(), pub.Marshal()) {
		t.Fatal("the request does not hold the session public key")
	}

	f.cert = nil
	_, err = c.SignTargetCert(t.Context(), sid, "alice", pub.Marshal())
	require.Error(t, err, "an answer without a certificate")

	f.calls.Store(0)
	f.err = connect.NewError(connect.CodeUnavailable, errors.New("down"))
	_, err = c.SignTargetCert(t.Context(), sid, "alice", pub.Marshal())
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	assert.EqualValues(t, 1, f.calls.Load(), "no retry")
}

// Enroll and every heartbeat report HostCertCapability with the connector
// types: the server starts host_cert_required sessions only on such an instance.
func TestReportsHostCertCapability(t *testing.T) {
	assert.Contains(t, connectors(), "ssh-hostcert")
	e := newPipeEnv(t, 10)
	assert.Contains(t, e.p.heartbeat().GetConnectors(), HostCertCapability)
}
