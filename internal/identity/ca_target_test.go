package identity

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// targetStand is a seeded organization whose resource is an ssh resource
// with the ssh_ca credential and an open session on f.InstanceID.
type targetStand struct {
	svc     *Service
	pool    *pgxpool.Pool
	f       dbtest.Fixture
	session uuid.UUID
}

func newTargetStand(t testing.TB, config string) targetStand {
	t.Helper()
	pool, _ := dbtest.New(t)
	box, err := secretbox.New(bytes.Repeat([]byte{7}, 32), nil)
	require.NoError(t, err)
	svc := New(pool, nil, Config{Box: box})
	f := dbtest.Seed(t, pool)
	s := targetStand{svc: svc, pool: pool, f: f}
	s.exec(t, "UPDATE resource SET config = $2 WHERE id = $1", f.ResourceID, config)
	s.exec(t, `INSERT INTO credential (org_id, resource_id, kind, ciphertext, key_id, slot)
		VALUES ($1, $2, 'ssh_ca', '\x00', 'test', 'primary')`, f.OrgID, f.ResourceID)
	s.session = f.StartSession(t, pool, f.MemberID)
	return s
}

func (s targetStand) exec(t testing.TB, sql string, args ...any) {
	t.Helper()
	_, err := s.pool.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

func (s targetStand) sign(login string, pub ssh.PublicKey) (*ssh.Certificate, error) {
	return s.svc.SignTargetCert(context.Background(), s.f.OrgID, s.f.InstanceID, s.session, login, pub)
}

func TestSignTargetCert(t *testing.T) {
	s := newTargetStand(t, `{"host": "10.0.0.1", "login": "alice"}`)
	pub := newHostKey(t)

	before := time.Now()
	cert, err := s.sign("alice", pub)
	require.NoError(t, err)
	target, _, err := s.svc.CAKeys(context.Background(), s.f.OrgID)
	require.NoError(t, err)
	user, err := s.svc.UserCAPublicKeys(context.Background(), s.f.OrgID)
	require.NoError(t, err)
	assert.Equal(t, uint32(ssh.UserCert), cert.CertType)
	assert.Equal(t, []string{"alice"}, cert.ValidPrincipals)
	assert.Equal(t, "werbot:"+s.session.String(), cert.KeyId)
	assert.Equal(t, uint64(6*time.Minute/time.Second), cert.ValidBefore-cert.ValidAfter)
	assert.InDelta(t, before.Add(-time.Minute).Unix(), int64(cert.ValidAfter), 2) //nolint:gosec // test time
	assert.Equal(t, target[0], authorizedLine(cert.SignatureKey))
	assert.NotEqual(t, user[0], authorizedLine(cert.SignatureKey), "the user CA never signs target certificates")
	assert.Equal(t, map[string]string{"permit-pty": ""}, cert.Extensions)
	assert.Empty(t, cert.CriticalOptions)
	assert.Equal(t, pub.Marshal(), cert.Key.Marshal())

	serials := map[uint64]bool{}
	for range 100 {
		c, err := s.sign("alice", pub)
		require.NoError(t, err)
		assert.NotZero(t, c.Serial)
		serials[c.Serial] = true
	}
	assert.Len(t, serials, 100, "serials repeat")

	for _, cfg := range []string{
		`{"host": "10.0.0.1", "login": "alice", "portForwarding": true}`,
		`{"host": "10.0.0.1", "login": "alice", "remoteForwarding": true}`,
	} {
		s.exec(t, "UPDATE resource SET config = $2 WHERE id = $1", s.f.ResourceID, cfg)
		cert, err = s.sign("alice", pub)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"permit-pty": "", "permit-port-forwarding": ""}, cert.Extensions, cfg)
	}

	next := rotateCA(t, s.svc, s.pool, s.f.OrgID, CAPurposeTarget)
	cert, err = s.sign("alice", pub)
	require.NoError(t, err)
	assert.Equal(t, target[0], authorizedLine(cert.SignatureKey), "a rotating target CA still signs with the current key")
	assert.NotEqual(t, next, authorizedLine(cert.SignatureKey))
}

// An agent session uses agent_login when it is set; a person always uses login.
func TestSignTargetCertAgentLogin(t *testing.T) {
	s := newTargetStand(t, `{"host": "10.0.0.1", "login": "alice", "agentLogin": "agent"}`)
	pub := newHostKey(t)
	person := s.session
	agent := dbtest.Agent(t, s.pool, s.f.OrgID, s.f.MemberID, "bot")
	run := dbtest.AgentRun(t, s.pool, s.f.OrgID, agent, 10, 1)
	s.session = s.f.StartSession(t, s.pool, s.f.MemberID)
	s.exec(t, "UPDATE session SET agent_run_id = $2 WHERE id = $1", s.session, run)

	cert, err := s.sign("agent", pub)
	require.NoError(t, err)
	assert.Equal(t, []string{"agent"}, cert.ValidPrincipals)
	_, err = s.sign("alice", pub)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "an agent asks for the person's login")

	s.session = person
	cert, err = s.sign("alice", pub)
	require.NoError(t, err)
	assert.Equal(t, []string{"alice"}, cert.ValidPrincipals)
	_, err = s.sign("agent", pub)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "a person asks for the agent login")

	s.exec(t, "UPDATE resource SET config = $2 WHERE id = $1", s.f.ResourceID, `{"host": "10.0.0.1", "login": "alice", "agentLogin": ""}`)
	s.exec(t, "UPDATE session SET agent_run_id = $2 WHERE id = $1", s.session, run)
	cert, err = s.sign("alice", pub)
	require.NoError(t, err, "an agent without agent_login uses login")
	assert.Equal(t, []string{"alice"}, cert.ValidPrincipals)
}

func TestSignTargetCertRejects(t *testing.T) {
	s := newTargetStand(t, `{"host": "10.0.0.1", "login": "alice"}`)
	ctx := context.Background()
	pub := newHostKey(t)

	t.Run("session not served here", func(t *testing.T) {
		_, err := s.svc.SignTargetCert(ctx, s.f.OrgID, s.f.OtherInstanceID, s.session, "alice", pub)
		require.ErrorIs(t, err, apperr.ErrNotFound)
		other := seedOrg(t, s.pool, "Other")
		_, err = s.svc.SignTargetCert(ctx, other, s.f.InstanceID, s.session, "alice", pub)
		require.ErrorIs(t, err, apperr.ErrNotFound)
		_, err = s.svc.SignTargetCert(ctx, s.f.OrgID, s.f.InstanceID, uuid.New(), "alice", pub)
		require.ErrorIs(t, err, apperr.ErrNotFound)
	})
	t.Run("closed session", func(t *testing.T) {
		c := s
		c.session = s.f.StartSession(t, s.pool, s.f.MemberID)
		s.exec(t, "UPDATE session SET ended_at = now(), end_reason = 'closed' WHERE id = $1", c.session)
		_, err := c.sign("alice", pub)
		require.ErrorIs(t, err, apperr.ErrNotFound)
	})
	t.Run("login", func(t *testing.T) {
		_, err := s.sign("root", pub)
		require.ErrorIs(t, err, apperr.ErrPermissionDenied)
		require.ErrorContains(t, err, "login does not match resource")
	})
	t.Run("rsa key", func(t *testing.T) {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		require.NoError(t, err)
		rsaPub, err := ssh.NewPublicKey(&k.PublicKey)
		require.NoError(t, err)
		_, err = s.sign("alice", rsaPub)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	})
	t.Run("empty login", func(t *testing.T) {
		s.exec(t, "UPDATE resource SET config = $2 WHERE id = $1", s.f.ResourceID, `{"host": "10.0.0.1"}`)
		defer s.exec(t, "UPDATE resource SET config = $2 WHERE id = $1", s.f.ResourceID, `{"host": "10.0.0.1", "login": "alice"}`)
		_, err := s.sign("", pub)
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
		require.ErrorContains(t, err, "resource login is empty")
	})
	t.Run("not ssh_ca", func(t *testing.T) {
		s.exec(t, "UPDATE credential SET kind = 'password' WHERE resource_id = $1", s.f.ResourceID)
		_, err := s.sign("alice", pub)
		require.ErrorIs(t, err, ErrNotSSHCA)
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
		s.exec(t, "DELETE FROM credential WHERE resource_id = $1", s.f.ResourceID)
		_, err = s.sign("alice", pub)
		require.ErrorIs(t, err, ErrNotSSHCA, "no primary credential")
		s.exec(t, `INSERT INTO credential (org_id, resource_id, kind, ciphertext, key_id, slot)
			VALUES ($1, $2, 'ssh_ca', '\x00', 'test', 'primary')`, s.f.OrgID, s.f.ResourceID)
		s.exec(t, "UPDATE resource SET type = 'telnet' WHERE id = $1", s.f.ResourceID)
		_, err = s.sign("alice", pub)
		require.ErrorIs(t, err, ErrNotSSHCA)
	})
}

// A child session gets no certificate: its parent has the credential. The
// parent of the same resource and instance does.
func TestSignTargetCertRefusesChild(t *testing.T) {
	s := newTargetStand(t, `{"host": "10.0.0.1", "login": "alice"}`)
	pub, parent := newHostKey(t), s.session
	s.session = s.f.StartSession(t, s.pool, s.f.MemberID)
	_, err := s.sign("alice", pub)
	require.NoError(t, err, "positive control: no child yet")
	s.exec(t, "UPDATE session SET parent_id = $2 WHERE id = $1", s.session, parent)
	_, err = s.sign("alice", pub)
	require.ErrorIs(t, err, apperr.ErrNotFound)
	s.session = parent
	_, err = s.sign("alice", pub)
	require.NoError(t, err, "positive control: the parent")
}
