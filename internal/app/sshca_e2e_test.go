package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/hostagent"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// TestE2EHostEnrollConnect: a host enrolled with werbot host enroll
// registers its ssh_ca resource; a command through the gateway logs in with
// a per-session target certificate for the resource login, valid 6 minutes.
func TestE2EHostEnrollConnect(t *testing.T) {
	s := startStack(t)
	h := s.enrollHost(t, "web-1", "")
	lastCert(h.target)

	assert.Equal(t, "hi\n", s.echo(t, h))
	cert := lastCert(h.target)
	require.NotNil(t, cert, "the target accepted a certificate")
	assert.Equal(t, []string{"alice"}, cert.ValidPrincipals)
	assert.Equal(t, uint64(6*time.Minute/time.Second), cert.ValidBefore-cert.ValidAfter)
	sid, ok := strings.CutPrefix(cert.KeyId, "werbot:")
	require.True(t, ok, cert.KeyId)

	ctx := context.Background()
	var n int
	require.NoError(t, s.pool.QueryRow(ctx, `SELECT count(*) FROM audit_event WHERE action = 'session.start'
		AND data->>'session_id' = $1 AND target_id = $2`, sid, h.resource.String()).Scan(&n))
	assert.Equal(t, 1, n, "the certificate names the session")
	for action, target := range map[string]uuid.UUID{"host.enroll": h.id, "resource.create": h.resource} {
		require.NoError(t, s.pool.QueryRow(ctx, "SELECT count(*) FROM audit_event WHERE action = $1 AND target_id = $2",
			action, target.String()).Scan(&n))
		assert.Equal(t, 1, n, action)
	}
}

// TestE2EUserCertRejectedByTarget: a certificate of the organization's user
// CA (stage 9) does not log in to an enrolled host, which trusts only the
// target CA.
func TestE2EUserCertRejectedByTarget(t *testing.T) {
	s := startStack(t)
	h := s.enrollHost(t, "web-1", "")
	ctx := context.Background()
	var org uuid.UUID
	require.NoError(t, s.pool.QueryRow(ctx, "SELECT org_id FROM membership WHERE user_id = $1", s.alice).Scan(&org))
	ca, err := s.services(t).Identity.UserCA(ctx, org)
	require.NoError(t, err)
	key := newSigner(t)
	cert, err := sshca.Sign(ca, key.PublicKey(), sshca.Identity{OrgID: org, UserID: uuid.MustParse(s.alice),
		CLISessionID: uuid.New(), Login: "alice"}, time.Now(), sshca.UserCertTTL)
	require.NoError(t, err)
	require.Contains(t, cert.ValidPrincipals, "alice")
	signer, err := gossh.NewCertSigner(cert, key)
	require.NoError(t, err)

	_, err = gossh.Dial("tcp", h.target.Addr, &gossh.ClientConfig{User: "alice", Auth: []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second}) //nolint:gosec // the test target
	require.ErrorContains(t, err, "unable to authenticate")
}

// TestE2EHostCertRequiredBareKey: a host_cert_required resource whose target
// offers a bare host key is refused as a host key mismatch, and no key is
// pinned.
func TestE2EHostCertRequiredBareKey(t *testing.T) {
	s := startStack(t)
	host, port := hostPort(t, s.target.Addr)
	id := s.createResource(t, s.gatewayID, "bare", "ssh", &sshv1.Config{Host: host, Port: port, Login: "root", HostCertRequired: true},
		s.target.Password, true)

	require.Eventually(t, func() bool {
		out, _ := s.exec(t, s.gwSSH, "alice+bare", "echo hi")
		return strings.Contains(out, "SSH host key mismatch for bare")
	}, settle, 100*time.Millisecond)
	var n int
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT count(*) FROM resource_host_key WHERE resource_id = $1", id).Scan(&n))
	assert.Zero(t, n, "no host key is pinned")
}

// TestE2ERotation: commands keep working through a rotation of the host and
// target CAs: before the renewal (old certificate, old target key), after
// it (next-generation certificate, both target keys) and after both finish.
func TestE2ERotation(t *testing.T) {
	s := startStack(t)
	h := s.enrollHost(t, "web-1", "")
	ctx := context.Background()
	oldTarget := h.caOf(t, "target").GetPublicKey()
	for _, purpose := range []string{"host", "target"} {
		_, err := h.cas.StartRotation(ctx, connect.NewRequest(&werbotv1.StartRotationRequest{Purpose: purpose}))
		require.NoError(t, err, purpose)
		assert.Equal(t, int32(1), h.caOf(t, purpose).GetHostsPending(), purpose)
	}
	nextHost := h.caOf(t, "host").GetNextPublicKey()
	assert.Equal(t, "hi\n", s.echo(t, h), "rotating: the old certificate and the old target key")
	assert.Equal(t, oldTarget, authorized(lastCert(h.target).SignatureKey), "target certificates keep the current key")

	oldCert, oldCAs := h.files(t)
	require.NoError(t, hostagent.Renew(ctx, h.env))
	cert, cas := h.files(t)
	assert.Len(t, cas, 2, "both target CA keys")
	assert.Equal(t, nextHost, authorized(cert.SignatureKey), "the next host CA signs the renewed certificate")
	h.reload(t)
	require.Eventually(t, func() bool { return s.echo(t, h) == "hi\n" }, 2*time.Second, 50*time.Millisecond,
		"renewed during the rotation: the snapshot trusts the next host CA key")
	h.target.SetCA(oldCert, oldCAs)
	assert.Equal(t, "hi\n", s.echo(t, h), "rotating: the snapshot still trusts the current host CA key")
	h.reload(t)
	for _, purpose := range []string{"host", "target"} {
		assert.Zero(t, h.caOf(t, purpose).GetHostsPending(), purpose)
		res, err := h.cas.FinishRotation(ctx, connect.NewRequest(&werbotv1.FinishRotationRequest{Purpose: purpose}))
		require.NoError(t, err, purpose)
		assert.Equal(t, int32(2), res.Msg.GetCa().GetGeneration(), purpose)
	}

	require.Eventually(t, func() bool { return s.echo(t, h) == "hi\n" }, settle, 100*time.Millisecond)
	assert.Equal(t, h.caOf(t, "target").GetPublicKey(), authorized(lastCert(h.target).SignatureKey), "signed by the new target key")
	require.NoError(t, hostagent.Renew(ctx, h.env))
	_, cas = h.files(t)
	require.Len(t, cas, 1, "only the new target CA key")
	assert.Equal(t, h.caOf(t, "target").GetPublicKey(), authorized(cas[0]))
	h.reload(t)
	assert.Equal(t, "hi\n", s.echo(t, h), "after the rotation")
}

// TestE2ERevokedHost: revoking a host reaches the gateway within 2 s and
// refuses its current and its older certificate (one serial); the host can
// no longer renew.
func TestE2ERevokedHost(t *testing.T) {
	s := startStack(t)
	h := s.enrollHost(t, "web-1", "")
	first, cas := h.files(t)
	require.NoError(t, hostagent.Renew(context.Background(), h.env))
	h.reload(t)
	require.Equal(t, "hi\n", s.echo(t, h))

	_, err := h.hosts.RevokeHost(context.Background(), connect.NewRequest(&werbotv1.HostServiceRevokeHostRequest{Id: h.id.String()}))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return strings.Contains(s.echo(t, h), "SSH host key mismatch for web-1")
	}, 2*time.Second, 50*time.Millisecond, "the revoked serial reaches the snapshot within 2s")
	h.target.SetCA(first, cas)
	assert.Contains(t, s.echo(t, h), "SSH host key mismatch for web-1", "the older certificate has the same serial")
	assert.ErrorContains(t, hostagent.Renew(context.Background(), h.env), "host revoked")
}

// TestE2EAgentLogin: an agent's command on an ssh_ca resource with
// agent_login logs in as that login with a certificate for it only.
func TestE2EAgentLogin(t *testing.T) {
	s := startStack(t)
	s.setSSHAddress(t)
	h := s.enrollHost(t, "srv", "agent")
	assert.Equal(t, []string{"alice"}, lastCert(h.target).ValidPrincipals, "a person logs in as the resource login")
	_, p := s.cliLogin(t, false)
	m := s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"})

	out := m.exec(t, "uname")
	assert.Equal(t, "Linux\n", out.Stdout)
	cert := lastCert(h.target)
	require.NotNil(t, cert)
	assert.Equal(t, []string{"agent"}, cert.ValidPrincipals, "the target saw the user agent")
}

func authorized(k gossh.PublicKey) string {
	return strings.TrimSpace(string(gossh.MarshalAuthorizedKey(k)))
}
