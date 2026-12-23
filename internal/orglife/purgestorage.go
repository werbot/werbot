package orglife

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// LeaveStorage gives up what the organization orgID has in store, a storage of the
// installation that is not in use now and keeps its purge from ending
// (purgeReport.former). Nothing there is deleted. The instance admin with email answers for
// it: the audit log of the installation has the event, and so has organization.purged.
// The next run goes on without it. where says what stays, in words.
func LeaveStorage(ctx context.Context, pool *pgxpool.Pool, orgID uuid.UUID, store, email string) (where string, err error) {
	err = dbx.System(ctx, pool, dbx.ReasonPurge, func(tx pgx.Tx) error {
		var name string
		var stored []byte
		err := tx.QueryRow(ctx, "SELECT name, purge_report FROM organization WHERE id = $1 AND purge_started_at IS NOT NULL FOR NO KEY UPDATE", orgID).
			Scan(&name, &stored)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no purge of organization %s has begun: %w", orgID, apperr.ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("orglife: leave storage: %w", err)
		}
		report, err := decodeReport(stored)
		if err != nil {
			return err
		}
		at := report.Stores[store]
		if !report.waitsFor(store) || store == report.InUse {
			return fmt.Errorf("the purge of organization %s does not wait for a storage %q: %w", orgID, store, apperr.ErrFailedPrecondition)
		}
		var admin uuid.UUID
		err = tx.QueryRow(ctx, "SELECT id FROM users WHERE lower(email) = lower($1) AND instance_admin", strings.TrimSpace(email)).Scan(&admin)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%q is not the email of an instance admin: %w", email, apperr.ErrPermissionDenied)
		}
		if err != nil {
			return fmt.Errorf("orglife: leave storage: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE organization SET purge_report = purge_report || jsonb_build_object('left', coalesce(purge_report->'left', '{}')
			|| jsonb_build_object($2::text, jsonb_build_object('by', $3::uuid, 'at', now()))) WHERE id = $1`, orgID, store, admin); err != nil {
			return fmt.Errorf("orglife: leave storage: %w", err)
		}
		where = fmt.Sprintf("%d recordings and %d exports under %s", at.Recordings, at.Exports, strings.Join(at.Prefixes, " and "))
		return auditlog.Write(ctx, tx, auditlog.Event{ActorUserID: &admin, ActorKind: "user", Action: "organization.purge_storage_left",
			TargetType: "organization", TargetID: orgID.String(), Data: map[string]any{"org_id": orgID, "name": name, "store": store,
				"prefixes": at.Prefixes, "recordings": at.Recordings, "exports": at.Exports, "via": "werbot-server"}})
	})
	return where, err
}
