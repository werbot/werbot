package sshconnector

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

func TestSSHCAExec(t *testing.T) {
	st := newCAStand(t)
	for range 2 {
		s := st.session(t, st.tg.Addr, &sshv1.Config{Login: "alice", HostCertRequired: true})
		stdout, code := attachExec(s, "echo ok", strings.NewReader(""))
		require.NoError(t, wait(t, serve(t.Context(), s)))
		require.Equal(t, "ok\n", stdout.String())
		require.Equal(t, 0, *code)
		require.Equal(t, []string{"alice"}, recvCert(t, st.tg).ValidPrincipals)
	}
	calls := st.signCalls()
	require.Len(t, calls, 2, "one signature per session")
	for _, c := range calls {
		require.Equal(t, "alice", c.login)
		pub, err := gossh.ParsePublicKey(c.key)
		require.NoError(t, err)
		require.Equal(t, gossh.KeyAlgoED25519, pub.Type())
	}
	require.NotEqual(t, calls[0].key, calls[1].key, "a key pair per session")
	require.Equal(t, []string{st.tg.Addr, st.tg.Addr}, st.checkedAddrs(), "the host certificate is checked at host:port")
}

func TestSSHCAAgentLogin(t *testing.T) {
	st := newCAStand(t)
	cfg := &sshv1.Config{Login: "alice", AgentLogin: "agent", HostCertRequired: true}

	s := st.session(t, st.tg.Addr, cfg)
	s.User.Agent = &gateway.Agent{ID: uuid.New(), RunID: uuid.New()}
	attachExec(s, "echo ok", strings.NewReader(""))
	require.NoError(t, wait(t, serve(t.Context(), s)))
	require.Equal(t, []string{"agent"}, recvCert(t, st.tg).ValidPrincipals, "the target logs the agent in as agent_login")

	s = st.session(t, st.tg.Addr, cfg) // the person
	attachExec(s, "echo ok", strings.NewReader(""))
	require.NoError(t, wait(t, serve(t.Context(), s)))
	require.Equal(t, []string{"alice"}, recvCert(t, st.tg).ValidPrincipals)

	calls := st.signCalls()
	require.Equal(t, "agent", calls[0].login)
	require.Equal(t, "alice", calls[1].login)

	// agent_login belongs to ssh_ca only: a password logs the agent in as login
	pw := &gateway.Session{User: gateway.User{Agent: &gateway.Agent{ID: uuid.New()}},
		Secret: gateway.Secret{Kind: "password", Value: []byte("pw")}, PinKey: acceptKey}
	c, err := clientConfig(t.Context(), pw, &sshv1.Config{Login: "alice", AgentLogin: "agent"}, time.Second)
	require.NoError(t, err)
	require.Equal(t, "alice", c.User)

	// an agent on a resource without agent_login logs in as login
	s = st.session(t, st.tg.Addr, &sshv1.Config{Login: "alice", HostCertRequired: true})
	s.User.Agent = &gateway.Agent{ID: uuid.New(), RunID: uuid.New()}
	c, err = clientConfig(t.Context(), s, &sshv1.Config{Login: "alice", HostCertRequired: true}, time.Second)
	require.NoError(t, err)
	require.Equal(t, "alice", c.User)
	require.Equal(t, "alice", st.signCalls()[2].login)
}

func TestSSHCAWrongPrincipal(t *testing.T) {
	st := newCAStand(t)
	s := st.session(t, st.tg.Addr, &sshv1.Config{Login: "alice", HostCertRequired: true})
	s.SignCert = func(_ context.Context, _ string, pub []byte) ([]byte, error) { return st.sign("bob", pub) }
	attachExec(s, "echo ok", strings.NewReader(""))
	require.ErrorContains(t, wait(t, serve(t.Context(), s)), "unable to authenticate")
}

func TestSSHCACertForOtherKey(t *testing.T) {
	st := newCAStand(t)
	addr, accepted := unreachedTarget(t)
	s := st.session(t, addr, &sshv1.Config{Login: "alice", HostCertRequired: true})
	other := newSigner(t).PublicKey().Marshal()
	s.SignCert = func(_ context.Context, login string, _ []byte) ([]byte, error) { return st.sign(login, other) }
	attachExec(s, "echo ok", strings.NewReader(""))
	require.ErrorContains(t, wait(t, serve(t.Context(), s)), "certificate does not match the session key")
	require.Empty(t, accepted, "the target saw a connection")

	s.SignCert = func(_ context.Context, _ string, pub []byte) ([]byte, error) { return pub, nil } // a bare key
	attachExec(s, "echo ok", strings.NewReader(""))
	require.ErrorContains(t, wait(t, serve(t.Context(), s)), "not a certificate")
	require.Empty(t, accepted, "the target saw a connection")
}

func TestSSHCASignError(t *testing.T) {
	st := newCAStand(t)
	addr, accepted := unreachedTarget(t)
	s := st.session(t, addr, &sshv1.Config{Login: "alice", HostCertRequired: true})
	s.SignCert = func(context.Context, string, []byte) ([]byte, error) {
		return nil, errors.New("unavailable: server down")
	}
	attachExec(s, "echo ok", strings.NewReader(""))
	require.ErrorContains(t, wait(t, serve(t.Context(), s)), "unavailable: server down")
	require.Empty(t, accepted, "the target saw a connection")

	s.SignCert = nil
	attachExec(s, "echo ok", strings.NewReader(""))
	require.ErrorContains(t, wait(t, serve(t.Context(), s)), "ssh_ca requires certificate signing")
	require.Empty(t, accepted, "the target saw a connection")
}

func TestHostCertRequired(t *testing.T) {
	st := newCAStand(t)
	cfg := &sshv1.Config{Login: "alice", HostCertRequired: true}
	s := st.session(t, st.tg.Addr, cfg)
	attachExec(s, "echo ok", strings.NewReader(""))
	require.NoError(t, wait(t, serve(t.Context(), s)))

	bare := sshtest.StartTarget(t, "", nil) // a bare host key, no client authentication
	s = st.session(t, bare.Addr, cfg)
	attachExec(s, "echo ok", strings.NewReader(""))
	err := wait(t, serve(t.Context(), s))
	require.ErrorIs(t, err, gateway.ErrHostKeyMismatch)
	require.ErrorIs(t, err, gateway.ErrHostCertRequired)
	require.ErrorContains(t, err, "expected a host certificate")

	// a password resource that requires a host certificate is checked the same way
	s = st.session(t, bare.Addr, cfg)
	s.Secret = gateway.Secret{Kind: "password", Value: []byte("pw")}
	attachExec(s, "echo ok", strings.NewReader(""))
	require.ErrorIs(t, wait(t, serve(t.Context(), s)), gateway.ErrHostCertRequired)

	addr, accepted := unreachedTarget(t)
	s = st.session(t, addr, cfg)
	s.CheckHostCert = nil
	attachExec(s, "echo ok", strings.NewReader(""))
	require.ErrorContains(t, wait(t, serve(t.Context(), s)), "host certificate check")
	require.Empty(t, accepted, "the target saw a connection")
}

// A TOFU resource on a host with a certificate pins the bare key, before
// and after the host certificate changes.
func TestTOFUIgnoresHostCertificate(t *testing.T) {
	st := newCAStand(t)
	type pin struct {
		alg string
		key []byte
	}
	var pins []pin
	for i := range 2 {
		if i == 1 {
			st.tg.SetCA(st.hostCert(t), []gossh.PublicKey{st.targetCA.PublicKey()})
		}
		s := st.session(t, st.tg.Addr, &sshv1.Config{Login: "alice"})
		s.PinKey = func(alg string, key []byte) error { pins = append(pins, pin{alg, key}); return nil }
		s.CheckHostCert = func(string, []byte) error { t.Error("CheckHostCert called for a TOFU resource"); return nil }
		attachExec(s, "echo ok", strings.NewReader(""))
		require.NoError(t, wait(t, serve(t.Context(), s)))
	}
	want := pin{gossh.KeyAlgoED25519, st.hostKey.PublicKey().Marshal()}
	require.Equal(t, []pin{want, want}, pins)
}

func TestTOFUAlgosDefaultWithoutCerts(t *testing.T) {
	// x/crypto v0.60 defaultHostKeyAlgos without the certificate algorithms:
	// no ssh-dss (dropped by v0.59), ML-DSA and the ML-DSA-44 + Ed25519
	// composite (added by v0.60) included (preflight C12)
	require.Equal(t, []string{
		"ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521",
		"rsa-sha2-256", "rsa-sha2-512", "ssh-rsa", "ssh-ed25519",
		"ssh-mldsa-44", "ssh-mldsa-65", "ssh-mldsa-87", "ssh-mldsa44-ed25519",
	}, tofuHostKeyAlgos)
	known := slices.Concat(gossh.SupportedAlgorithms().HostKeys, gossh.InsecureAlgorithms().HostKeys)
	var bare []string
	for _, a := range known {
		if !strings.Contains(a, "-cert") { // v01 and composite certificate names
			bare = append(bare, a)
		}
	}
	require.ElementsMatch(t, bare, tofuHostKeyAlgos, "every bare host key algorithm of the library, nothing else")
}
