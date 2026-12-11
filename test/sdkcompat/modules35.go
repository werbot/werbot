//go:build !windows

package main

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/gateway"
)

// compat35 uses the module services of stage 35: snapshot parts, session
// requirements, module credentials, gateway calls and reports, credential
// issuers and the gateway services.
func init() {
	sdk.Register(sdk.Module{Name: "compat35", Features: []sdk.Feature{sdk.FeatureDynamicDBUsers, sdk.FeatureRotation},
		Init: initServer35, InitGateway: initGateway35})
}

func initServer35(ctx context.Context, h sdk.Host) error {
	h.AddSnapshotPart(part{})
	h.AddSessionRequirement(requirement{})
	h.HandleGatewayCall("compat35.lease", func(_ context.Context, gw sdk.GatewayCaller, req []byte) ([]byte, error) {
		_, _, _ = gw.OrgID, gw.PoolID, gw.InstanceID
		return req, nil
	})
	return pgx.BeginFunc(ctx, h.DB(), func(tx pgx.Tx) error {
		gw := sdk.GatewayCaller{}
		info, err := h.Credentials().Info(ctx, gw, uuid.Nil, "primary")
		if errors.Is(err, sdk.ErrNotFound) {
			return nil
		}
		_, _, _ = info.ID, info.Kind, info.Username
		if info.Ref {
			return sdk.ErrInvalidCredential
		}
		if err := h.Credentials().Replace(ctx, tx, gw, uuid.Nil, "primary", []byte("x"), info.Version); errors.Is(err, sdk.ErrCredentialChanged) {
			return err
		}
		return h.SnapshotChanged(ctx, tx, uuid.Nil)
	})
}

func initGateway35(ctx context.Context, h sdk.GatewayHost) error {
	_ = h.SnapshotPart("compat35")
	h.OnSnapshot(func(context.Context) error { return nil })
	h.AddCredentialIssuer(issuer{})
	if _, err := h.Call(ctx, "compat35.lease", nil); err != nil {
		return err
	}
	if err := h.Report(ctx, "compat35.ended", nil); err != nil {
		return err
	}
	r, ok := h.Resource(uuid.Nil)
	if !ok || !h.Owner(r.ID) {
		return nil
	}
	s, _, err := h.Credential(ctx, r.ID, "admin")
	if err != nil {
		return err
	}
	if c, err := h.DialSSH(ctx, r, s); err == nil {
		_ = c.Close()
	}
	if c, err := h.DialTarget(ctx, "tcp", "db:5432"); err == nil {
		_ = c.Close()
	}
	_, err = gateway.ClientTLS("verify-full", "", "db", nil)
	return err
}

// part is an empty snapshot part.
type part struct{}

func (part) Name() string { return "compat35" }

func (part) Build(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) ([]byte, error) {
	return make([]byte, 0, sdk.MaxSnapshotPart>>20), nil
}

// requirement asks for nothing.
type requirement struct{}

func (requirement) Feature() sdk.Feature { return sdk.FeatureDynamicDBUsers }

func (requirement) Require(_ context.Context, q sdk.RequirementQuery) (sdk.Requirement, error) {
	_, _, _, _ = q.OrgID, q.ResourceID, q.UserID, q.Agent
	return sdk.Requirement{Required: false, Admin: false}, nil
}

// issuer applies to nothing.
type issuer struct{}

func (issuer) Feature() sdk.Feature            { return sdk.FeatureDynamicDBUsers }
func (issuer) Types() []string                 { return []string{"postgres"} }
func (issuer) Applies(r gateway.Resource) bool { return r.Type == "" }

func (issuer) Issue(_ context.Context, s gateway.Session, admin gateway.Secret) (gateway.Secret, func(context.Context) error, error) {
	_, _, _ = s.ID, s.User.Agent, s.Resource.MaxDuration
	return admin, func(context.Context) error { return nil }, nil
}
