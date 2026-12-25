package inventory

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"log/slog"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// newHostKey returns a fresh ed25519 host key for the new pool name of orgID in
// OpenSSH PEM, sealed with the key of the organization.
func (g *Gateways) newHostKey(ctx context.Context, orgID uuid.UUID, name string) (ciphertext []byte, keyID string, err error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", err
	}
	blk, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		return nil, "", err
	}
	ciphertext, keyID, err = g.keys.Seal(ctx, orgID, pem.EncodeToMemory(blk))
	switch {
	case err == nil:
		return ciphertext, keyID, nil
	case orgkey.Unavailable(err):
		return nil, "", hostKeyUnread(ctx, orgID, name, err)
	}
	slog.ErrorContext(ctx, "gateway host key not sealed", "org_id", orgID, "gateway", name, "err", err)
	return nil, "", errOrgKey
}

// poolCreated hands unassigned resources to the first pool of the organization, except those of types without kinds, and audits the pool.
// The lock waits for transactions that saved a resource without a pool (see pickGateway).
func poolCreated(ctx context.Context, st *dbq.Queries, tx pgx.Tx, a actor, orgID, id uuid.UUID, name string) error {
	if err := st.LockOrgPools(ctx, orgID); err != nil {
		return err
	}
	if _, err := st.AssignUnpooledResources(ctx, dbq.AssignUnpooledResourcesParams{GatewayID: id, OrgID: orgID, KindlessTypes: kindlessTypes()}); err != nil {
		return err
	}
	return a.audit(ctx, tx, orgID, "gateway.create", "gateway", id, map[string]any{"name": name})
}

// Create adds a pool with a new host key. The first pool of the organization
// takes every resource without one, except those of types without kinds. No room left in the plan is
// sdk.ErrLimitReached; the pool "local" takes a place too.
func (g *Gateways) Create(ctx context.Context, name string) (Gateway, error) {
	if n := utf8.RuneCountInString(name); n < 1 || n > maxGatewayName {
		return Gateway{}, invalid("gateway name must be 1 to %d characters", maxGatewayName)
	}
	p, err := gatewayAdmin(ctx)
	if err != nil {
		return Gateway{}, err
	}
	org := g.PlanLimits.For(ctx, p.OrgID)
	// Before the transaction: a wait for the key holds no connection and no lock.
	ct, keyID, err := g.newHostKey(ctx, p.OrgID, name)
	if err != nil {
		return Gateway{}, err
	}
	var out Gateway
	err = g.admin(ctx, func(p principal.Principal, st *dbq.Queries, tx pgx.Tx) error {
		// Before the insert and LockOrgPools, so that two creations never wait for each other.
		if err := org.Check(ctx, tx, sdk.LimitGatewayPools); err != nil {
			return err
		}
		row, err := st.CreateGateway(ctx, dbq.CreateGatewayParams{OrgID: p.OrgID, Name: name, HostKeyCiphertext: ct, HostKeyKeyID: keyID})
		if isUniqueViolation(err) {
			return fmt.Errorf("gateway name already used: %w", apperr.ErrAlreadyExists)
		}
		if err != nil {
			return err
		}
		out = Gateway{ID: row.ID, OrgID: p.OrgID, Name: name, CreatedAt: row.CreatedAt, Relay: row.Relay, RelayURL: g.relayURL(row.ID, row.Relay)}
		return poolCreated(ctx, st, tx, userActor(ctx, p), p.OrgID, row.ID, name)
	})
	return out, err
}
