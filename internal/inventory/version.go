package inventory

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/version"
)

// versionPolicy is the gateway version policy of this server with the
// operator's installation.gateway_min_version as it is now.
func versionPolicy(ctx context.Context, st *dbq.Queries) (version.GatewayPolicy, error) {
	override, err := st.GetGatewayMinVersion(ctx)
	if err != nil {
		return version.GatewayPolicy{}, err
	}
	return version.NewGatewayPolicy(version.Version, override), nil
}

// CheckVersion returns ErrFailedPrecondition for a gateway version the
// server does not accept.
func (g *Gateways) CheckVersion(ctx context.Context, orgID uuid.UUID, gatewayVersion string) error {
	return dbx.InOrg(ctx, g.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		return checkVersion(ctx, newStore(tx), gatewayVersion)
	})
}

func checkVersion(ctx context.Context, st *dbq.Queries, gatewayVersion string) error {
	policy, err := versionPolicy(ctx, st)
	if err != nil {
		return err
	}
	return policy.Check(gatewayVersion)
}

// checkEnrollVersion is checkVersion for a gateway with a valid join token;
// it logs a refusal, never the token.
func checkEnrollVersion(ctx context.Context, st *dbq.Queries, r EnrollRequest) error {
	err := checkVersion(ctx, st, r.Version)
	if errors.Is(err, apperr.ErrFailedPrecondition) {
		slog.WarnContext(ctx, "gateway enroll rejected", "version", r.Version, "hostname", r.Hostname)
	}
	return err
}
