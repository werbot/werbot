package app

import (
	"bytes"
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/tunnel"
)

// Each pool snapshot resource carries its configuration version, the
// resource's updated_at in microseconds, which GetProbeCredential checks
// (Ruling C16): a configuration change moves it.
func TestSnapshotCarriesConfigVersion(t *testing.T) {
	s := newAgentStage(t)
	ctx := context.Background()
	pg := s.pg(t)
	version := func() (snap, db int64) {
		t.Helper()
		got, err := buildSnapshot(ctx, s.d.Snapshots, s.f.OrgID, s.f.GatewayID)
		require.NoError(t, err)
		for _, r := range got.GetResources() {
			if r.GetId() == pg.String() {
				snap = r.GetConfigVersion()
			}
		}
		require.NoError(t, s.pool.QueryRow(ctx, "SELECT (extract(epoch FROM updated_at) * 1000000)::bigint FROM resource WHERE id = $1", pg).Scan(&db))
		return snap, db
	}
	snap, db := version()
	require.Equal(t, db, snap)
	s.exec(t, "UPDATE resource SET updated_at = now() + interval '1 minute' WHERE id = $1", pg)
	moved, db := version()
	require.Equal(t, db, moved)
	require.Greater(t, moved, snap)
}

// GetProbeCredential reveals the primary slot only for a type whose check
// reads it (redis, ReadonlyPrimary), with the same pool, status and
// configuration checks as the agent_readonly slot and the agent slot's
// version rule; the primary of any other type is InvalidArgument (Ruling G1).
func TestProbeCredentialPrimarySlot(t *testing.T) {
	s := newAgentStage(t)
	ctx := context.Background()
	var cache uuid.UUID
	require.NoError(t, s.pool.QueryRow(ctx, `INSERT INTO resource (org_id, name, type, category, config, gateway_id)
		VALUES ($1, 'cache', 'redis', 'databases', '{"host":"cache","username":"app","agentUsername":"agent"}', $2)
		RETURNING id`, s.f.OrgID, s.f.GatewayID).Scan(&cache))
	require.NoError(t, s.stage4.d.Credential.Set(ctx, s.f.OrgID, cache, credential.SlotPrimary, connector.CredentialPassword, primaryPW))
	require.NoError(t, s.stage4.d.Credential.Set(ctx, s.f.OrgID, cache, credential.SlotAgentReadonly, connector.CredentialPassword, agentPW))
	pg := s.pg(t)
	gw := tunnel.Gateway{ID: s.f.GatewayID, InstanceID: s.f.InstanceID, OrgID: s.f.OrgID}
	config := func(id uuid.UUID) (v int64) {
		require.NoError(t, s.pool.QueryRow(ctx, "SELECT (extract(epoch FROM updated_at) * 1000000)::bigint FROM resource WHERE id = $1", id).Scan(&v))
		return v
	}

	sec, version, err := s.d.Credentials.ProbeCredential(ctx, gw, cache, config(cache), credential.SlotPrimary)
	require.NoError(t, err)
	if !bytes.Equal(sec.Value, primaryPW) {
		t.Fatal("the redis check did not get the primary credential")
	}
	require.GreaterOrEqual(t, version, config(cache))

	_, _, err = s.d.Credentials.ProbeCredential(ctx, gw, pg, config(pg), credential.SlotPrimary)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "a type without ReadonlyPrimary")
	_, _, err = s.d.Credentials.ProbeCredential(ctx, gw, cache, config(cache), "x")
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "an unknown slot")

	other := tunnel.Gateway{ID: s.f.OtherGatewayID, InstanceID: s.f.OtherInstanceID, OrgID: s.f.OrgID}
	_, _, err = s.d.Credentials.ProbeCredential(ctx, other, cache, config(cache), credential.SlotPrimary)
	require.ErrorIs(t, err, apperr.ErrNotFound, "another pool")
	_, _, err = s.d.Credentials.ProbeCredential(ctx, gw, cache, config(cache)-1, credential.SlotPrimary)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "an older configuration")
	s.readonlyStatus(t, cache, "none")
	_, _, err = s.d.Credentials.ProbeCredential(ctx, gw, cache, config(cache), credential.SlotPrimary)
	require.ErrorIs(t, err, apperr.ErrNotFound, "status none")
}
