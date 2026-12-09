package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	hostmodules "github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/tunnel"
	"github.com/werbot/werbot/sdk"
)

var adminPW = []byte("admin-pw-marker")

// answerReq is the requirement of the module "dyn": the answer it holds, or
// err; it keeps the last query.
type answerReq struct {
	answer atomic.Pointer[sdk.Requirement]
	err    atomic.Pointer[error]
	last   atomic.Pointer[sdk.RequirementQuery]
}

func (r *answerReq) Feature() sdk.Feature { return sdk.FeatureDynamicDBUsers }

func (r *answerReq) Require(_ context.Context, q sdk.RequirementQuery) (sdk.Requirement, error) {
	r.last.Store(&q)
	if e := r.err.Load(); e != nil {
		return sdk.Requirement{}, *e
	}
	return *r.answer.Load(), nil
}

func (r *answerReq) set(a sdk.Requirement) { r.answer.Store(&a) }

// withRequirement gives the services of s the module host of "dyn" (licensed)
// with r, the instance of the fixture pool running dyn and the postgres
// resource pg an admin credential; it returns the snapshot config version
// of a resource.
func withRequirement(t *testing.T, s agentStage, r *answerReq, pg uuid.UUID) func(uuid.UUID) int64 {
	t.Helper()
	r.set(sdk.Requirement{})
	h := hostmodules.New(hostmodules.Config{Pool: s.pool, Metrics: metrics.NewRegistry(), Logger: slog.New(slog.DiscardHandler),
		Mutating: map[string]bool{}, Grant: func(string) (bool, bool) { return true, true }, Credentials: s.stage4.d.Credential,
		Subscribe: func(string, string, func(context.Context, string)) {}},
		[]sdk.Module{{Name: "dyn", Features: []sdk.Feature{sdk.FeatureDynamicDBUsers},
			Init: func(_ context.Context, h sdk.Host) error { h.AddSessionRequirement(r); return nil }}})
	require.NoError(t, h.Init(t.Context(), http.NewServeMux(), nil))
	s.stage4.d.modules = h
	s.exec(t, "UPDATE gateway_instance SET modules = '{dyn}' WHERE id IN ($1, $2)", s.f.InstanceID, s.f.OtherInstanceID)
	require.NoError(t, s.stage4.d.Credential.SetAdmin(context.Background(), s.f.OrgID, pg, "wb_admin", connector.CredentialPassword, adminPW, ""))
	return func(id uuid.UUID) (v int64) {
		require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT (extract(epoch FROM updated_at) * 1000000)::bigint FROM resource WHERE id = $1", id).Scan(&v))
		return v
	}
}

// TestGetProbeCredentialAdmin: the admin slot reaches an instance of the
// resource's pool that runs a module whose requirement (no user) asked for
// it, with its login name and version; nothing else gets it, and no audit
// event carries it.
func TestGetProbeCredentialAdmin(t *testing.T) {
	s := newAgentStage(t)
	ctx := context.Background()
	pg := s.pg(t)
	r := &answerReq{}
	config := withRequirement(t, s, r, pg)
	gw := tunnel.Gateway{ID: s.f.GatewayID, InstanceID: s.f.InstanceID, OrgID: s.f.OrgID}
	probe := func(gw tunnel.Gateway) (tunnel.Secret, int64, error) {
		return s.d.Credentials.ProbeCredential(ctx, gw, pg, config(pg), credential.SlotAdmin)
	}

	r.set(sdk.Requirement{Admin: true})
	sec, version, err := probe(gw)
	require.NoError(t, err, "positive control")
	assert.Equal(t, adminPW, sec.Value)
	assert.Equal(t, "wb_admin", sec.Username)
	assert.GreaterOrEqual(t, version, config(pg))
	q := r.last.Load()
	assert.Nil(t, q.UserID, "a credential read outside a session")
	assert.Equal(t, pg, q.ResourceID)

	other := tunnel.Gateway{ID: s.f.OtherGatewayID, InstanceID: s.f.OtherInstanceID, OrgID: s.f.OrgID}
	_, _, err = probe(other)
	require.ErrorIs(t, err, apperr.ErrNotFound, "another pool, although its instance runs the module")
	s.exec(t, "UPDATE gateway_instance SET modules = '{}' WHERE id = $1", s.f.InstanceID)
	_, _, err = probe(gw)
	require.ErrorIs(t, err, apperr.ErrNotFound, "the instance does not run the module")
	s.exec(t, "UPDATE gateway_instance SET modules = '{dyn}' WHERE id = $1", s.f.InstanceID)
	r.set(sdk.Requirement{Required: true})
	_, _, err = probe(gw)
	require.ErrorIs(t, err, apperr.ErrNotFound, "Required alone reveals nothing")

	var leaked int
	require.NoError(t, s.pool.QueryRow(ctx, "SELECT count(*) FROM audit_event WHERE data::text LIKE '%' || $1 || '%'", string(adminPW)).Scan(&leaked))
	assert.Zero(t, leaked)
}

// TestGetProbeCredentialModuleRoute: the primary slot of a type without
// ReadonlyPrimary reaches a module that asked for the admin credential;
// without one the readonly check's answer stays InvalidArgument (Ruling
// T4a-pre). A stale configuration and a failed requirement refuse it.
func TestGetProbeCredentialModuleRoute(t *testing.T) {
	s := newAgentStage(t)
	ctx := context.Background()
	pg := s.pg(t)
	r := &answerReq{}
	config := withRequirement(t, s, r, pg)
	gw := tunnel.Gateway{ID: s.f.GatewayID, InstanceID: s.f.InstanceID, OrgID: s.f.OrgID}

	r.set(sdk.Requirement{Admin: true})
	sec, _, err := s.d.Credentials.ProbeCredential(ctx, gw, pg, config(pg), credential.SlotPrimary)
	require.NoError(t, err, "positive control")
	assert.Equal(t, primaryPW, sec.Value)
	_, _, err = s.d.Credentials.ProbeCredential(ctx, gw, pg, config(pg)-1, credential.SlotPrimary)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "an older configuration")

	r.set(sdk.Requirement{Required: true})
	_, _, err = s.d.Credentials.ProbeCredential(ctx, gw, pg, config(pg), credential.SlotPrimary)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "no module asked: the readonly check's answer")

	failed := errors.New("settings unavailable")
	r.err.Store(&failed)
	_, _, err = s.d.Credentials.ProbeCredential(ctx, gw, pg, config(pg), credential.SlotAdmin)
	require.ErrorIs(t, err, failed, "a failed requirement reveals nothing")
	r.err.Store(nil)

	sec, _, err = s.d.Credentials.ProbeCredential(ctx, gw, pg, config(pg), credential.SlotAgentReadonly)
	require.NoError(t, err, "the readonly check is unchanged")
	assert.Equal(t, agentPW, sec.Value)
}

// TestCredentialVersionMatchesProbe: Credentials.Info gives the version the
// probe gives for the same slot; a resource edit moves both, and a Replace
// at the old one is ErrCredentialChanged.
func TestCredentialVersionMatchesProbe(t *testing.T) {
	s := newAgentStage(t)
	ctx := context.Background()
	pg := s.pg(t)
	r := &answerReq{}
	config := withRequirement(t, s, r, pg)
	r.set(sdk.Requirement{Admin: true})
	gw := tunnel.Gateway{ID: s.f.GatewayID, InstanceID: s.f.InstanceID, OrgID: s.f.OrgID}
	versions := func() (probe, info int64) {
		_, probe, err := s.d.Credentials.ProbeCredential(ctx, gw, pg, config(pg), credential.SlotPrimary)
		require.NoError(t, err)
		i, err := s.stage4.d.Credential.Info(ctx, s.f.OrgID, s.f.GatewayID, pg, credential.SlotPrimary)
		require.NoError(t, err)
		return probe, i.Version
	}
	probe, info := versions()
	assert.Equal(t, probe, info)

	s.exec(t, "UPDATE resource SET updated_at = now() + interval '1 minute' WHERE id = $1", pg)
	moved, movedInfo := versions()
	assert.Equal(t, moved, movedInfo)
	assert.Greater(t, moved, probe)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return s.stage4.d.Credential.Replace(ctx, tx, s.f.OrgID, s.f.GatewayID, pg, credential.SlotPrimary, []byte("x"), probe)
	})
	require.ErrorIs(t, err, sdk.ErrCredentialChanged)
}

// TestTunnelRequirements: the tunnel adapter asks the module host, reads the
// modules of an instance of the organization only and reveals the admin
// slot with its login name; a missing one is NotFound.
func TestTunnelRequirements(t *testing.T) {
	s := newAgentStage(t)
	ctx := context.Background()
	pg := s.pg(t)
	r := &answerReq{}
	withRequirement(t, s, r, pg)
	r.set(sdk.Requirement{Required: true, Admin: true})
	req := s.d.Requirements
	user := s.f.MemberID
	required, admin, err := req.Require(ctx, sdk.RequirementQuery{OrgID: s.f.OrgID, ResourceID: pg, UserID: &user})
	require.NoError(t, err)
	assert.Equal(t, []string{"dyn"}, required)
	assert.Equal(t, []string{"dyn"}, admin)

	mods, err := req.InstanceModules(ctx, s.f.OrgID, s.f.InstanceID)
	require.NoError(t, err)
	assert.Equal(t, []string{"dyn"}, mods)
	_, err = req.InstanceModules(ctx, uuid.New(), s.f.InstanceID)
	require.ErrorIs(t, err, apperr.ErrNotFound, "an instance of another organization")

	sec, err := req.AdminCredential(ctx, s.f.OrgID, pg)
	require.NoError(t, err)
	assert.Equal(t, tunnel.Secret{Kind: "password", Value: adminPW, Username: "wb_admin"}, sec)
	_, err = req.AdminCredential(ctx, s.f.OrgID, s.f.ResourceID)
	require.ErrorIs(t, err, apperr.ErrNotFound)
}
