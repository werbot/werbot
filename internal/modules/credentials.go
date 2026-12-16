package modules

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// Credentials is the credential service for the module's gateways.
func (m *module) Credentials() sdk.Credentials { return credentials{c: m.host.cfg.Credentials} }

// credentials is sdk.Credentials over the credential service: gw names the
// organization and the pool; a missing credential is sdk.ErrNotFound.
type credentials struct {
	sdk.Implemented
	c *credential.Service
}

func (c credentials) Info(ctx context.Context, gw sdk.GatewayCaller, resourceID uuid.UUID, slot string) (sdk.CredentialInfo, error) {
	info, err := c.c.Info(ctx, gw.OrgID, gw.PoolID, resourceID, slot)
	return info, sdkNotFound(err)
}

func (c credentials) Replace(ctx context.Context, tx pgx.Tx, gw sdk.GatewayCaller, resourceID uuid.UUID, slot string, value []byte, version int64) error {
	return sdkNotFound(c.c.Replace(ctx, tx, gw.OrgID, gw.PoolID, resourceID, slot, value, version))
}

// sdkNotFound is err with apperr.ErrNotFound as sdk.ErrNotFound.
func sdkNotFound(err error) error {
	if errors.Is(err, apperr.ErrNotFound) {
		return sdk.ErrNotFound
	}
	return err
}
