package system

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/system/dbq"
)

// LicenseInfo is the installation id and its license state.
type LicenseInfo struct {
	InstallationID uuid.UUID
	State          license.State
}

// invalidLicense is a refused token: its message is the license error text
// and it maps to InvalidArgument.
type invalidLicense struct{ err error }

func (e invalidLicense) Error() string   { return e.err.Error() }
func (e invalidLicense) Unwrap() []error { return []error{e.err, apperr.ErrInvalidArgument} }

// Get reads the license from the database, verified like Load.
func (l *Licenses) Get(ctx context.Context) (LicenseInfo, error) {
	id, p, err := l.read(ctx)
	if err != nil {
		return LicenseInfo{}, err
	}
	return LicenseInfo{InstallationID: id, State: license.StateAt(p, l.cfg.Now())}, nil
}

// Set verifies token and replaces the stored license with it. A malformed,
// untrusted, foreign or expired token is refused and nothing is stored.
func (l *Licenses) Set(ctx context.Context, p principal.Principal, token string) (LicenseInfo, error) {
	pl, payload, sig, err := license.Parse(token)
	if err != nil {
		return LicenseInfo{}, invalidLicense{err}
	}
	now := l.cfg.Now()
	var info LicenseInfo
	err = dbx.System(ctx, l.cfg.Pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		id, err := q.LockInstallation(ctx)
		if err != nil {
			return err
		}
		if err := orgstate.RequireAdmin(ctx, tx, p.UserID); err != nil {
			return err
		}
		if err := license.Verify(pl, payload, sig, l.cfg.Keys, id.String()); err != nil {
			return invalidLicense{err}
		}
		if !now.Before(pl.ExpiresAt) {
			return invalidLicense{license.ErrExpired}
		}
		info = LicenseInfo{InstallationID: id, State: license.StateAt(&pl, now)}
		if _, err := q.DeleteLicense(ctx); err != nil {
			return err
		}
		if err := q.InsertLicense(ctx, dbq.InsertLicenseParams{ID: pl.ID, Payload: payload, Signature: sig,
			Kid: pl.KID, State: string(info.State.Status), UploadedBy: &p.UserID}); err != nil {
			return err
		}
		return auditChange(ctx, tx, p, "license.set", pl.ID, map[string]any{"license_id": pl.ID, "customer": pl.Customer,
			"expires_at": pl.ExpiresAt, "features": pl.Features})
	})
	if err != nil {
		return LicenseInfo{}, err
	}
	l.reload(ctx) // read-your-writes here; the NOTIFY reloads every replica
	return info, nil
}

// Delete removes the stored license: apperr.ErrNotFound when there is none.
func (l *Licenses) Delete(ctx context.Context, p principal.Principal) error {
	err := dbx.System(ctx, l.cfg.Pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		if _, err := q.LockInstallation(ctx); err != nil {
			return err
		}
		if err := orgstate.RequireAdmin(ctx, tx, p.UserID); err != nil {
			return err
		}
		ids, err := q.DeleteLicense(ctx)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return fmt.Errorf("license: %w", apperr.ErrNotFound)
		}
		return auditChange(ctx, tx, p, "license.delete", ids[0], map[string]any{"license_id": ids[0]})
	})
	if err != nil {
		return err
	}
	l.reload(ctx) // read-your-writes here; the NOTIFY reloads every replica
	return nil
}

// auditChange audits a license change by p as an event of the installation
// and notifies every replica.
func auditChange(ctx context.Context, tx pgx.Tx, p principal.Principal, action, licenseID string, data map[string]any) error {
	if err := auditlog.Write(ctx, tx, auditlog.Event{ActorUserID: &p.UserID, ActorKind: "user",
		Action: action, TargetType: "license", TargetID: licenseID, IP: clientip.From(ctx), Data: data}); err != nil {
		return err
	}
	return dbq.New(tx).NotifyLicenseChanged(ctx)
}
