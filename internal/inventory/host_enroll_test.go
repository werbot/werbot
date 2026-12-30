package inventory_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

var clientIP = netip.MustParseAddr("192.0.2.10")

func enrollIn(token string, key ssh.PublicKey, principals ...string) inventory.EnrollInput {
	return inventory.EnrollInput{Token: token, Hostname: "web-1.example", Principals: principals, HostKey: key, IP: clientIP}
}

// hostRow is the stored state of an enrolled host.
type hostRow struct {
	principals []string
	serial     int64
	renewed    time.Time
	resourceID *uuid.UUID
}

func (e hostEnv) host(t *testing.T, id uuid.UUID) hostRow {
	t.Helper()
	var r hostRow
	require.NoError(t, e.sys.QueryRow(context.Background(),
		"SELECT principals, cert_serial, last_renewed_at, resource_id FROM ssh_host WHERE id = $1", id).
		Scan(&r.principals, &r.serial, &r.renewed, &r.resourceID))
	return r
}

func (e hostEnv) uses(t *testing.T, id uuid.UUID) int {
	return e.count(t, "SELECT uses FROM host_join_token WHERE id = $1", id)
}

func (e hostEnv) enrollAudit(t *testing.T, hostID uuid.UUID) (kind string, data map[string]any) {
	t.Helper()
	var raw []byte
	require.NoError(t, e.sys.QueryRow(context.Background(),
		"SELECT actor_kind, data FROM audit_event WHERE action = 'host.enroll' AND target_type = 'ssh_host' AND target_id = $1 ORDER BY id DESC LIMIT 1",
		hostID.String()).Scan(&kind, &raw))
	require.NoError(t, json.Unmarshal(raw, &data))
	return kind, data
}

func TestEnrollNewHost(t *testing.T) {
	e := setupHosts(t)
	tok, raw := e.joinToken(t, nil, 0)
	key := hostKey(t)
	en, err := e.enroll(t, enrollIn(raw, key, "127.0.0.1", "web-1"))
	require.NoError(t, err)

	c := en.Certificate
	assert.Equal(t, uint32(ssh.HostCert), c.CertType)
	assert.Equal(t, []string{"127.0.0.1", "web-1"}, c.ValidPrincipals)
	assert.Equal(t, uint64((30*24*time.Hour+time.Minute)/time.Second), c.ValidBefore-c.ValidAfter)
	assert.Equal(t, key.Marshal(), c.Key.Marshal())
	assert.Equal(t, e.ca.host.PublicKey().Marshal(), c.SignatureKey.Marshal())
	row := e.host(t, en.HostID)
	assert.Positive(t, row.serial)
	assert.EqualValues(t, row.serial, c.Serial)
	assert.Equal(t, []string{"127.0.0.1", "web-1"}, row.principals)
	assert.Equal(t, []string{keyLine(e.ca.target.PublicKey())}, en.TargetCAKeys)
	assert.Equal(t, []string{keyLine(e.ca.host.PublicKey())}, en.HostCAKeys)
	assert.Nil(t, en.ResourceID)
	assert.Equal(t, 1, e.uses(t, tok.ID))

	kind, data := e.enrollAudit(t, en.HostID)
	assert.Equal(t, "system", kind)
	assert.Equal(t, map[string]any{"host_id": en.HostID.String(), "token_id": tok.ID.String(), "fingerprint": ssh.FingerprintSHA256(key),
		"hostname": "web-1.example", "client_ip": clientIP.String(), "new": true}, data)
}

func TestEnrollIdempotent(t *testing.T) {
	e := setupHosts(t)
	tok, raw := e.joinToken(t, nil, 0)
	key := hostKey(t)
	first, err := e.enroll(t, enrollIn(raw, key, "web-1"))
	require.NoError(t, err)
	before := e.host(t, first.HostID)

	again, err := e.enroll(t, enrollIn(raw, key, "web-1", "10.0.0.1"))
	require.NoError(t, err)
	assert.Equal(t, first.HostID, again.HostID)
	assert.Equal(t, first.Certificate.Serial, again.Certificate.Serial)
	after := e.host(t, first.HostID)
	assert.Equal(t, []string{"web-1", "10.0.0.1"}, after.principals)
	assert.True(t, after.renewed.After(before.renewed), "last_renewed_at grows")
	assert.Equal(t, 1, e.uses(t, tok.ID), "a known host spends no use")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM ssh_host"))
	_, data := e.enrollAudit(t, first.HostID)
	assert.Equal(t, false, data["new"])
}

func TestEnrollHostRejects(t *testing.T) {
	e := setupHosts(t)
	ctx := context.Background()
	_, revoked := e.joinToken(t, nil, 0)
	revokedTok, err := e.hosts.ListJoinTokens(e.ctx, e.ownerP())
	require.NoError(t, err)
	require.NoError(t, e.hosts.RevokeJoinToken(e.ctx, e.ownerP(), revokedTok[0].ID))
	expiredTok, expired := e.joinToken(t, nil, 0)
	_, err = e.sys.Exec(ctx, "UPDATE host_join_token SET expires_at = now() - interval '1 second' WHERE id = $1", expiredTok.ID)
	require.NoError(t, err)
	_, single := e.joinToken(t, nil, 1)
	firstKey := hostKey(t)
	_, err = e.enroll(t, enrollIn(single, firstKey, "web-1"))
	require.NoError(t, err)
	_, err = e.enroll(t, enrollIn(single, firstKey, "web-1"))
	require.NoError(t, err, "max_uses bounds new hosts only")

	for name, token := range map[string]string{"unknown": "wht_" + strings.Repeat("A", 43), "revoked": revoked,
		"expired": expired, "exhausted": single, "malformed": "nope"} {
		_, err := e.enroll(t, enrollIn(token, hostKey(t), "web-2"))
		require.ErrorIs(t, err, inventory.ErrInvalidJoinToken, name)
		assert.Equal(t, inventory.ErrInvalidJoinToken.Error(), err.Error(), "%s: one text", name)
		if strings.Contains(err.Error(), token) {
			t.Fatal("the refusal echoes the join token")
		}
	}

	tok, raw := e.joinToken(t, nil, 0)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	rsaPub, err := ssh.NewPublicKey(&rsaKey.PublicKey)
	require.NoError(t, err)
	many := make([]string, 33)
	for i := range many {
		many[i] = "h" + strings.Repeat("x", i)
	}
	long := strings.Repeat("a", 254)
	for name, in := range map[string]inventory.EnrollInput{
		"rsa key":       enrollIn(raw, rsaPub, "web-3"),
		"no key":        enrollIn(raw, nil, "web-3"),
		"wildcard":      enrollIn(raw, hostKey(t), "*.example.com"),
		"question mark": enrollIn(raw, hostKey(t), "web?"),
		"comma":         enrollIn(raw, hostKey(t), "a,b"),
		"empty":         enrollIn(raw, hostKey(t), ""),
		"space":         enrollIn(raw, hostKey(t), "a b"),
		"long":          enrollIn(raw, hostKey(t), long),
		"none":          enrollIn(raw, hostKey(t)),
		"33 principals": enrollIn(raw, hostKey(t), many...),
		"hostname 254":  {Token: raw, Hostname: long, Principals: []string{"web-3"}, HostKey: hostKey(t), IP: clientIP},
		"no hostname":   {Token: raw, Principals: []string{"web-3"}, HostKey: hostKey(t), IP: clientIP},
	} {
		_, err := e.enroll(t, in)
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}
	assert.Equal(t, 0, e.uses(t, tok.ID))

	key := hostKey(t)
	en, err := e.enroll(t, enrollIn(raw, key, "web-3"))
	require.NoError(t, err)
	_, err = e.sys.Exec(ctx, "UPDATE ssh_host SET revoked_at = now() WHERE id = $1", en.HostID)
	require.NoError(t, err)
	_, err = e.enroll(t, enrollIn(raw, key, "web-3"))
	require.ErrorIs(t, err, inventory.ErrHostRevoked)
	assert.Equal(t, 1, e.uses(t, tok.ID), "a refused host spends no use")
}

func TestEnrollPrincipalTaken(t *testing.T) {
	e := setupHosts(t)
	ctx := context.Background()
	tok, raw := e.joinToken(t, nil, 0)
	keyA := hostKey(t)
	inA := enrollIn(raw, keyA, "web-1", "10.0.0.1")
	inA.Hostname = "a.example"
	a, err := e.enroll(t, inA)
	require.NoError(t, err)

	keyB := hostKey(t)
	_, err = e.enroll(t, enrollIn(raw, keyB, "web-2", "web-1"))
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "principal web-1 belongs to host a.example; revoke it first")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM ssh_host"))
	assert.Equal(t, 1, e.uses(t, tok.ID))

	_, err = e.enroll(t, inA)
	require.NoError(t, err, "the same host keeps its principals")

	_, err = e.sys.Exec(ctx, "UPDATE ssh_host SET revoked_at = now() WHERE id = $1", a.HostID)
	require.NoError(t, err)
	_, err = e.enroll(t, enrollIn(raw, keyB, "web-2", "web-1"))
	require.NoError(t, err, "a revoked host frees its principals")

	other := dbtest.Org(t, e.pool)
	op := principal.Principal{UserID: dbtest.User(t, e.pool, other, "owner"), OrgID: other, Role: "owner"}
	_, otherRaw, err := e.hosts.CreateJoinToken(e.ctx, op, "ci", nil, 0, 0)
	require.NoError(t, err)
	_, err = e.enroll(t, enrollIn(otherRaw, hostKey(t), "web-1"))
	require.NoError(t, err, "another organization's hosts do not count")
}

func TestEnrollRateLimit(t *testing.T) {
	e := setupHosts(t)
	tok, raw := e.joinToken(t, nil, 0)
	dbtest.OneRateWindow(t, e.pool)
	for range inventory.EnrollPerIP {
		_, err := e.enroll(t, enrollIn("wht_unknown", hostKey(t), "web-1"))
		require.ErrorIs(t, err, inventory.ErrInvalidJoinToken)
	}
	_, err := e.enroll(t, enrollIn(raw, hostKey(t), "web-1"))
	require.ErrorIs(t, err, apperr.ErrResourceExhausted)
	assert.Equal(t, 0, e.uses(t, tok.ID), "refused before the token lookup")

	in := enrollIn(raw, hostKey(t), "web-1")
	in.IP = netip.MustParseAddr("192.0.2.11")
	_, err = e.enroll(t, in)
	require.NoError(t, err, "another IP is not limited")
}

// TestEnrollSerialRedraw: a serial already held in the organization is drawn
// again once; a second collision fails the enrollment (G5).
func TestEnrollSerialRedraw(t *testing.T) {
	e := setupHosts(t)
	_, raw := e.joinToken(t, nil, 0)
	inventory.SetHostSerials(e.hosts, 7, 7, 9, 7, 7)
	a, err := e.enroll(t, enrollIn(raw, hostKey(t), "web-1"))
	require.NoError(t, err)
	assert.Equal(t, uint64(7), a.Certificate.Serial)
	b, err := e.enroll(t, enrollIn(raw, hostKey(t), "web-2"))
	require.NoError(t, err)
	assert.Equal(t, uint64(9), b.Certificate.Serial)
	_, err = e.enroll(t, enrollIn(raw, hostKey(t), "web-3"))
	require.Error(t, err)
	assert.Equal(t, 2, e.count(t, "SELECT count(*) FROM ssh_host"))
}
