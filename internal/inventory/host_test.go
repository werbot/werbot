package inventory_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

func TestCreateHostJoinToken(t *testing.T) {
	e := setupHosts(t)
	tok, raw, err := e.hosts.CreateJoinToken(e.ctx, e.ownerP(), "ci", map[string]string{"env": "prod"}, 0, 0)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(raw, inventory.HostJoinTokenPrefix))
	assert.Len(t, raw, len(inventory.HostJoinTokenPrefix)+43)
	assert.Equal(t, "ci", tok.Name)
	assert.Equal(t, map[string]string{"env": "prod"}, tok.Labels)
	assert.Nil(t, tok.MaxUses, "0 is no limit")
	require.NotNil(t, tok.ExpiresAt)
	assert.WithinDuration(t, time.Now().Add(24*time.Hour), *tok.ExpiresAt, time.Minute)
	assert.Equal(t, &e.owner, tok.CreatedBy)

	sum := sha256.Sum256([]byte(raw))
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM host_join_token WHERE token_hash = $1 AND max_uses IS NULL", sum[:]))
	assert.Equal(t, 0, e.count(t, "SELECT count(*) FROM host_join_token WHERE position($1 in row_to_json(host_join_token)::text) > 0", raw),
		"only the hash is stored")
	var data []byte
	require.NoError(t, e.pool.QueryRow(context.Background(),
		"SELECT data FROM audit_event WHERE action = 'host_join_token.create' AND target_id = $1 AND actor_user_id = $2",
		tok.ID.String(), e.ownerP().UserID).Scan(&data))
	assert.JSONEq(t, `{"name": "ci"}`, string(data))

	_, _, err = e.hosts.CreateJoinToken(e.ctx, e.ownerP(), "ci", nil, 8760*time.Hour, 100000)
	require.NoError(t, err, "the upper bounds pass")
	type args struct {
		name    string
		labels  map[string]string
		ttl     time.Duration
		maxUses int
	}
	for name, a := range map[string]args{
		"ttl 30m":      {name: "a", ttl: 30 * time.Minute},
		"ttl 8761h":    {name: "a", ttl: 8761 * time.Hour},
		"max uses -1":  {name: "a", maxUses: -1},
		"max uses big": {name: "a", maxUses: 100001},
		"bad label":    {name: "a", labels: map[string]string{"Bad Key": "x"}},
		"empty name":   {},
		"long name":    {name: strings.Repeat("a", 64)},
	} {
		_, _, err := e.hosts.CreateJoinToken(e.ctx, e.ownerP(), a.name, a.labels, a.ttl, a.maxUses)
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}

	member := dbtest.User(t, e.pool, e.org, "member")
	_, _, err = e.hosts.CreateJoinToken(e.ctx, principal.Principal{UserID: member, OrgID: e.org, Role: "member"}, "a", nil, 0, 0)
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.Equal(t, 2, e.count(t, "SELECT count(*) FROM host_join_token"))
}

func TestListRevokeHostJoinToken(t *testing.T) {
	e := setupHosts(t)
	first, _ := e.joinToken(t, nil, 1)
	second, _ := e.joinToken(t, map[string]string{"team": "ops"}, 0)

	got, err := e.hosts.ListJoinTokens(e.ctx, e.ownerP())
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, []uuid.UUID{first.ID, second.ID}, []uuid.UUID{got[0].ID, got[1].ID}, "by created_at")
	assert.Equal(t, 1, *got[0].MaxUses)
	assert.Equal(t, map[string]string{"team": "ops"}, got[1].Labels)
	raw, err := json.Marshal(got)
	require.NoError(t, err)
	if strings.Contains(strings.ToLower(string(raw)), "hash") {
		t.Fatal("listed tokens carry a hash")
	}

	require.NoError(t, e.hosts.RevokeJoinToken(e.ctx, e.ownerP(), first.ID))
	require.NoError(t, e.hosts.RevokeJoinToken(e.ctx, e.ownerP(), first.ID), "revoking twice is a no-op")
	got, err = e.hosts.ListJoinTokens(e.ctx, e.ownerP())
	require.NoError(t, err)
	assert.NotNil(t, got[0].RevokedAt)
	assert.Nil(t, got[1].RevokedAt)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'host_join_token.revoke' AND target_id = $1",
		first.ID.String()), "audited once")

	other := dbtest.Org(t, e.pool)
	otherOwner := dbtest.User(t, e.pool, other, "owner")
	op := principal.Principal{UserID: otherOwner, OrgID: other, Role: "owner"}
	assert.ErrorIs(t, e.hosts.RevokeJoinToken(e.ctx, op, second.ID), apperr.ErrNotFound)
	foreign, err := e.hosts.ListJoinTokens(e.ctx, op)
	require.NoError(t, err)
	assert.Empty(t, foreign)

	member := dbtest.User(t, e.pool, e.org, "member")
	mp := principal.Principal{UserID: member, OrgID: e.org, Role: "member"}
	_, err = e.hosts.ListJoinTokens(e.ctx, mp)
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.ErrorIs(t, e.hosts.RevokeJoinToken(e.ctx, mp, second.ID), apperr.ErrPermissionDenied)
}
