package app

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/tunnel"
)

// The token is a marker: tests compare the file only with bytes.Equal.
var clusterKubeconfig = []byte(`{"contexts":[{"name":"a","context":{"user":"u"}}],"users":[{"name":"u","user":{"token":"tok3n-marker"}}]}`)

// cluster inserts the kubernetes resource "cluster" served by the fixture pool
// with its kubeconfig.
func (s agentStage) cluster(t *testing.T) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	var id uuid.UUID
	require.NoError(t, s.pool.QueryRow(ctx, `INSERT INTO resource (org_id, name, type, category, config, gateway_id)
		VALUES ($1, 'cluster', 'kubernetes', 'containers', '{"mode":"kubeconfig","server":"https://k8s.example.test"}', $2)
		RETURNING id`, s.f.OrgID, s.f.GatewayID).Scan(&id))
	require.NoError(t, s.stage4.d.Credential.Set(ctx, s.f.OrgID, id, credential.SlotPrimary, connector.CredentialKubeconfig, clusterKubeconfig))
	return id
}

// GetProbeCredential reveals the primary credential of a type with a resource
// check (kubernetes, connector.Type PrimaryCheck) whatever the agent_readonly
// status is, only to an instance of the pool that serves the resource and only
// for the current configuration (Ruling C16). A type without it keeps the
// refusal.
func TestProbeCredentialPrimaryCheck(t *testing.T) {
	s := newAgentStage(t)
	ctx := context.Background()
	cluster := s.cluster(t)
	gw := tunnel.Gateway{ID: s.f.GatewayID, InstanceID: s.f.InstanceID, OrgID: s.f.OrgID}
	config := func(id uuid.UUID) (v int64) {
		require.NoError(t, s.pool.QueryRow(ctx, "SELECT (extract(epoch FROM updated_at) * 1000000)::bigint FROM resource WHERE id = $1", id).Scan(&v))
		return v
	}

	for _, status := range []string{"none", "pending"} {
		s.readonlyStatus(t, cluster, status)
		sec, version, err := s.d.Credentials.ProbeCredential(ctx, gw, cluster, config(cluster), credential.SlotPrimary)
		require.NoError(t, err, status)
		if !bytes.Equal(sec.Value, clusterKubeconfig) {
			t.Fatal("the check did not get the primary credential")
		}
		require.GreaterOrEqual(t, version, config(cluster))
	}

	other := tunnel.Gateway{ID: s.f.OtherGatewayID, InstanceID: s.f.OtherInstanceID, OrgID: s.f.OrgID}
	sec, _, err := s.d.Credentials.ProbeCredential(ctx, other, cluster, config(cluster), credential.SlotPrimary)
	require.ErrorIs(t, err, apperr.ErrNotFound, "another pool")
	require.Empty(t, sec.Value)
	_, _, err = s.d.Credentials.ProbeCredential(ctx, gw, cluster, config(cluster)-1, credential.SlotPrimary)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "an older configuration")

	pg := s.pg(t) // no PrimaryCheck, no ReadonlyPrimary
	sec, _, err = s.d.Credentials.ProbeCredential(ctx, gw, pg, config(pg), credential.SlotPrimary)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "a type without PrimaryCheck")
	require.Empty(t, sec.Value)
	s.readonlyStatus(t, pg, "none")
	_, _, err = s.d.Credentials.ProbeCredential(ctx, gw, pg, config(pg), credential.SlotPrimary)
	require.ErrorIs(t, err, apperr.ErrNotFound, "a type without PrimaryCheck, status none")
}

// The resource check does not depend on a module requirement: a failing one,
// which refuses the module route, does not refuse the primary of a
// PrimaryCheck type.
func TestProbeCredentialPrimaryCheckSkipsRequirements(t *testing.T) {
	s := newAgentStage(t)
	ctx := context.Background()
	pg := s.pg(t)
	r := &answerReq{}
	config := withRequirement(t, s, r, pg)
	cluster := s.cluster(t)
	gw := tunnel.Gateway{ID: s.f.GatewayID, InstanceID: s.f.InstanceID, OrgID: s.f.OrgID}

	failed := errors.New("settings unavailable")
	r.err.Store(&failed)
	_, _, err := s.d.Credentials.ProbeCredential(ctx, gw, pg, config(pg), credential.SlotPrimary)
	require.ErrorIs(t, err, failed, "positive control: the requirement fails")

	sec, _, err := s.d.Credentials.ProbeCredential(ctx, gw, cluster, config(cluster), credential.SlotPrimary)
	require.NoError(t, err)
	if !bytes.Equal(sec.Value, clusterKubeconfig) {
		t.Fatal("the check did not get the primary credential")
	}
}
