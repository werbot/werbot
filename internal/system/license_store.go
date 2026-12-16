package system

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/system/dbq"
)

// LicenseStore reads the installation and its stored license.
type LicenseStore interface {
	InstallationID(ctx context.Context) (uuid.UUID, error)
	// License returns nil when no license is stored.
	License(ctx context.Context) (*StoredLicense, error)
}

// StoredLicense is the license row: the exact signed payload bytes, the
// signature and the state the last check recorded.
type StoredLicense struct {
	Payload, Signature []byte
	State              string
}

// dbStore is the LicenseStore of the database; installation and license are
// installation-level tables without org_id.
type dbStore struct{ pool *pgxpool.Pool }

func (s dbStore) InstallationID(ctx context.Context) (id uuid.UUID, err error) {
	err = dbx.System(ctx, s.pool, dbx.ReasonInstance, func(tx pgx.Tx) (err error) {
		id, err = dbq.New(tx).InstallationID(ctx)
		return err
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("system: installation: %w", err)
	}
	return id, nil
}

func (s dbStore) License(ctx context.Context) (*StoredLicense, error) {
	var r dbq.GetLicenseRow
	err := dbx.System(ctx, s.pool, dbx.ReasonInstance, func(tx pgx.Tx) (err error) {
		r, err = dbq.New(tx).GetLicense(ctx)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("system: license: %w", err)
	}
	return &StoredLicense{Payload: r.Payload, Signature: r.Signature, State: r.State}, nil
}

// activeUsage returns the last usage count of the installation.
func (l *Licenses) activeUsage(ctx context.Context) (u dbq.InstallationUsageRow, err error) {
	err = dbx.System(ctx, l.cfg.Pool, dbx.ReasonUsage, func(tx pgx.Tx) (err error) {
		u, err = dbq.New(tx).InstallationUsage(ctx)
		return err
	})
	if err != nil {
		return dbq.InstallationUsageRow{}, fmt.Errorf("system: usage: %w", err)
	}
	return u, nil
}
