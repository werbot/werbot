package inventory_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// enrolledHost enrolls a new host with principals and returns its id and host key.
func (e hostEnv) enrolledHost(t *testing.T, principals ...string) (uuid.UUID, ssh.Signer) {
	t.Helper()
	_, raw := e.joinToken(t, nil, 0)
	s := newSigner(t)
	in := enrollIn(raw, s.PublicKey(), principals...)
	in.Signature = signEnroll(t, s, in)
	en, err := e.hosts.Enroll(context.Background(), in)
	require.NoError(t, err)
	return en.HostID, s
}

func (e hostEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := e.sys.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

func renewSig(t *testing.T, s ssh.Signer, id uuid.UUID, nonce []byte) []byte {
	t.Helper()
	sig, err := s.Sign(rand.Reader, sshca.RenewPayload(id, nonce))
	require.NoError(t, err)
	return ssh.Marshal(sig)
}

func beginRenew(t *testing.T, h *inventory.Hosts, id uuid.UUID) []byte {
	t.Helper()
	nonce, err := h.BeginRenew(context.Background(), id)
	require.NoError(t, err)
	return nonce
}

// renew runs BeginRenew and a correctly signed Renew of host id through h.
func renew(t *testing.T, h *inventory.Hosts, id uuid.UUID, s ssh.Signer) (inventory.Renewal, error) {
	t.Helper()
	nonce := beginRenew(t, h, id)
	return h.Renew(context.Background(), id, nonce, renewSig(t, s, id, nonce), s.PublicKey())
}

func TestRenew(t *testing.T) {
	e := setupHosts(t)
	id, s := e.enrolledHost(t, "127.0.0.1", "web-1")
	before := e.host(t, id)
	e.exec(t, "UPDATE ssh_host SET last_renewed_at = now() - interval '1 hour', cert_expires_at = now() + interval '1 day' WHERE id = $1", id)

	nonce := beginRenew(t, e.hosts, id)
	assert.Len(t, nonce, 32)
	var exp time.Time
	require.NoError(t, e.sys.QueryRow(context.Background(), "SELECT expires_at FROM host_renew_nonce WHERE host_id = $1", id).Scan(&exp))
	assert.WithinDuration(t, time.Now().Add(inventory.HostRenewNonceTTL), exp, 5*time.Second)

	r, err := e.hosts.Renew(context.Background(), id, nonce, renewSig(t, s, id, nonce), s.PublicKey())
	require.NoError(t, err)
	c := r.Certificate
	assert.Equal(t, uint32(ssh.HostCert), c.CertType)
	assert.EqualValues(t, before.serial, c.Serial, "the serial is kept")
	assert.Equal(t, []string{"127.0.0.1", "web-1"}, c.ValidPrincipals, "the principals are kept")
	assert.Equal(t, s.PublicKey().Marshal(), c.Key.Marshal())
	assert.Equal(t, e.ca.host.PublicKey().Marshal(), c.SignatureKey.Marshal())
	assert.Equal(t, []string{keyLine(e.ca.target.PublicKey())}, r.TargetCAKeys)
	assert.Equal(t, []string{keyLine(e.ca.host.PublicKey())}, r.HostCAKeys)

	after := e.host(t, id)
	assert.WithinDuration(t, time.Now(), after.renewed, time.Minute, "last_renewed_at grew")
	assert.Equal(t, before.principals, after.principals)
	assert.EqualValues(t, c.ValidBefore, e.count(t, "SELECT extract(epoch FROM cert_expires_at)::bigint FROM ssh_host WHERE id = $1", id),
		"cert_expires_at is the new certificate's")
	assert.Equal(t, 0, e.count(t, "SELECT count(*) FROM host_renew_nonce WHERE host_id = $1", id), "the nonce is spent")

	var kind string
	var raw []byte
	require.NoError(t, e.sys.QueryRow(context.Background(),
		"SELECT actor_kind, data FROM audit_event WHERE action = 'host.renew' AND target_type = 'ssh_host' AND target_id = $1", id.String()).
		Scan(&kind, &raw))
	assert.Equal(t, "system", kind)
	var data map[string]any
	require.NoError(t, json.Unmarshal(raw, &data))
	assert.Equal(t, map[string]any{"host_id": id.String(), "ca_generation": float64(1)}, data)

	_, err = e.hosts.Renew(context.Background(), id, nonce, renewSig(t, s, id, nonce), s.PublicKey())
	assert.ErrorIs(t, err, inventory.ErrInvalidRenewal, "a nonce is single use")
}

func TestRenewRejects(t *testing.T) {
	e := setupHosts(t)
	ctx := context.Background()
	id, s := e.enrolledHost(t, "web-1")
	other, os := e.enrolledHost(t, "web-2")

	_, err := e.hosts.BeginRenew(ctx, uuid.New())
	assert.ErrorIs(t, err, apperr.ErrNotFound, "unknown host")

	nonce := beginRenew(t, e.hosts, id)
	_, err = e.hosts.Renew(ctx, id, nonce, renewSig(t, os, id, nonce), s.PublicKey())
	assert.ErrorIs(t, err, inventory.ErrInvalidRenewal, "signed by another key")
	_, err = e.hosts.Renew(ctx, id, nonce, renewSig(t, s, id, nonce), s.PublicKey())
	assert.ErrorIs(t, err, inventory.ErrInvalidRenewal, "the refused renewal spent the nonce")

	nonce = beginRenew(t, e.hosts, id)
	sig := renewSig(t, s, id, nonce)
	sig[len(sig)-1] ^= 1
	_, err = e.hosts.Renew(ctx, id, nonce, sig, s.PublicKey())
	assert.ErrorIs(t, err, inventory.ErrInvalidRenewal, "corrupted signature")
	nonce = beginRenew(t, e.hosts, id)
	_, err = e.hosts.Renew(ctx, id, nonce, []byte("not a signature"), s.PublicKey())
	assert.ErrorIs(t, err, inventory.ErrInvalidRenewal, "malformed signature")

	nonce = beginRenew(t, e.hosts, id)
	_, err = e.hosts.Renew(ctx, id, nonce, renewSig(t, os, id, nonce), os.PublicKey())
	assert.ErrorIs(t, err, inventory.ErrHostKeyChanged, "another host key")
	assert.EqualError(t, err, "host key changed; run werbot host enroll: permission denied")

	nonce = beginRenew(t, e.hosts, id)
	e.exec(t, "UPDATE host_renew_nonce SET expires_at = now() - interval '1 second' WHERE host_id = $1", id)
	_, err = e.hosts.Renew(ctx, id, nonce, renewSig(t, s, id, nonce), s.PublicKey())
	assert.ErrorIs(t, err, inventory.ErrInvalidRenewal, "expired nonce")

	nonce = beginRenew(t, e.hosts, other)
	_, err = e.hosts.Renew(ctx, id, nonce, renewSig(t, s, id, nonce), s.PublicKey())
	assert.ErrorIs(t, err, inventory.ErrInvalidRenewal, "the nonce of another host")
	_, err = e.hosts.Renew(ctx, other, nonce, renewSig(t, os, other, nonce), os.PublicKey())
	require.NoError(t, err, "the other host's nonce is still good for it")

	nonce = beginRenew(t, e.hosts, id)
	require.NoError(t, e.hosts.Revoke(e.ctx, e.ownerP(), id))
	_, err = e.hosts.Renew(ctx, id, nonce, renewSig(t, s, id, nonce), s.PublicKey())
	assert.ErrorIs(t, err, inventory.ErrHostRevoked, "Renew of a revoked host")
	nonce = make([]byte, 32)
	e.exec(t, "INSERT INTO host_renew_nonce (host_id, nonce, expires_at) VALUES ($1, $2, now() + interval '1 minute')", id, nonce)
	_, err = e.hosts.Renew(ctx, id, nonce, renewSig(t, os, id, nonce), os.PublicKey())
	assert.ErrorIs(t, err, inventory.ErrHostRevoked, "revoked comes before any key check")
	_, err = e.hosts.BeginRenew(ctx, id)
	assert.ErrorIs(t, err, inventory.ErrHostRevoked, "BeginRenew of a revoked host")
	assert.Equal(t, 0, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'host.renew' AND target_id = $1", id.String()))
}

func TestRenewRateLimit(t *testing.T) {
	e := setupHosts(t)
	id, _ := e.enrolledHost(t, "web-1")
	other, _ := e.enrolledHost(t, "web-2")
	dbtest.OneRateWindow(t, e.pool)
	for range inventory.BeginRenewPerHost {
		beginRenew(t, e.hosts, id)
	}
	_, err := e.hosts.BeginRenew(context.Background(), id)
	require.ErrorIs(t, err, apperr.ErrResourceExhausted)
	assert.Equal(t, inventory.BeginRenewPerHost, e.count(t, "SELECT count(*) FROM host_renew_nonce WHERE host_id = $1", id),
		"the refused call stored no nonce")
	beginRenew(t, e.hosts, other)
}

// TestRenewNoncePerHost: BeginRenew deletes only its own host's expired
// nonces, never another host's (G16).
func TestRenewNoncePerHost(t *testing.T) {
	e := setupHosts(t)
	a, _ := e.enrolledHost(t, "web-1")
	b, bs := e.enrolledHost(t, "web-2")
	live := beginRenew(t, e.hosts, b)
	for _, id := range []uuid.UUID{a, b} {
		e.exec(t, "INSERT INTO host_renew_nonce (host_id, nonce, expires_at) VALUES ($1, $2, now() - interval '1 minute')", id, []byte("expired"))
	}

	beginRenew(t, e.hosts, a)
	assert.Equal(t, 0, e.count(t, "SELECT count(*) FROM host_renew_nonce WHERE host_id = $1 AND expires_at < now()", a), "own expired nonce deleted")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM host_renew_nonce WHERE host_id = $1 AND expires_at < now()", b), "other host's expired nonce kept")
	_, err := e.hosts.Renew(context.Background(), b, live, renewSig(t, bs, b, live), bs.PublicKey())
	require.NoError(t, err, "other host's live nonce kept")
}

// TestRenewHostChangedMeanwhile: the certificate is signed with no lock held
// (the hook's update would wait forever otherwise) and the transaction
// re-checks the host: revoked or re-enrolled meanwhile → refused, nothing
// stored (Ruling T5-b).
func TestRenewHostChangedMeanwhile(t *testing.T) {
	e := setupHosts(t)
	id, s := e.enrolledHost(t, "web-1")
	e.exec(t, "UPDATE ssh_host SET cert_expires_at = now() + interval '1 day' WHERE id = $1", id)
	meanwhile := func(sql string) func() {
		return func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := e.sys.Exec(ctx, sql, id)
			require.NoError(t, err, "the host row is not locked while signing")
		}
	}
	unchanged := "SELECT count(*) FROM ssh_host WHERE id = $1 AND cert_expires_at < now() + interval '2 days'"

	for name, sql := range map[string]string{
		"re-enrolled with other principals": "UPDATE ssh_host SET principals = '{web-9}' WHERE id = $1",
		"another serial":                    "UPDATE ssh_host SET cert_serial = cert_serial + 1 WHERE id = $1",
		"another stored key":                "UPDATE ssh_host SET host_key = host_key || ' x' WHERE id = $1",
	} {
		e.ca.onSign = meanwhile(sql)
		_, err := renew(t, e.hosts, id, s)
		assert.ErrorIs(t, err, apperr.ErrUnavailable, name)
		assert.ErrorContains(t, err, "concurrent enroll; retry", name)
		assert.Equal(t, 1, e.count(t, unchanged, id), name)
	}

	e.ca.onSign = meanwhile("UPDATE ssh_host SET revoked_at = now() WHERE id = $1")
	_, err := renew(t, e.hosts, id, s)
	assert.ErrorIs(t, err, inventory.ErrHostRevoked)
	assert.Equal(t, 1, e.count(t, unchanged, id))
	assert.Equal(t, 0, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'host.renew'"))
}
