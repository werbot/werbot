package orglife

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/dbx"
)

// finish makes the export ready and replaces the older ones with it. An error can mean that it is, so nothing is
// deleted after one but errExportGone.
func (e *Exports) finish(ctx context.Context, a ExportArgs, t *exportTarget, size int64, skipped int) error {
	return dbx.InOrg(ctx, e.pool, a.Org, uuid.Nil, func(tx pgx.Tx) error {
		// First, as in a start: of two exports that end at once the second sees the first.
		if _, err := tx.Exec(ctx, "SELECT FROM organization WHERE id = $1 FOR NO KEY UPDATE", a.Org); err != nil {
			return fmt.Errorf("orglife: lock organization: %w", err)
		}
		n, err := updateExport(ctx, tx, a, `status = 'ready', store = $3, enc_key = $4, object_key = $5, bytes = $6,
			skipped_recordings = $7, expires_at = now() + $8::interval`,
			t.kind, t.keyID, exportKey(a), size, skipped, ExportTTL)
		if err != nil {
			return err
		}
		if n == 0 {
			return e.overAlready(ctx, tx, a)
		}
		if err := auditExport(ctx, tx, a, "org_export.ready", map[string]any{"bytes": size, "skipped_recordings": skipped, "complete": skipped == 0}); err != nil {
			return err
		}
		return replaceOlder(ctx, tx, a, skipped)
	})
}

// overAlready is errExportGone unless the export is ready: then the object is in
// use.
func (e *Exports) overAlready(ctx context.Context, tx pgx.Tx, a ExportArgs) error {
	var ready bool
	err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM org_export WHERE org_id = $1 AND id = $2 AND status = 'ready')", a.Org, a.ExportID).Scan(&ready)
	if err == nil && !ready {
		err = errExportGone
	}
	return err
}

// replacedExport is an export that another one took the place of.
type replacedExport struct {
	ID      uuid.UUID
	Store   string
	Skipped int
}

// replaceOlder expires the ready exports of the organization before their time but
// for two: a, which became ready in tx, and the one that skipped the fewest
// recordings, when a skipped more. So an export that misses recordings never takes
// the place of a more complete one, and an organization keeps two archives at most.
// The caller holds the lock of the organization.
func replaceOlder(ctx context.Context, tx pgx.Tx, a ExportArgs, skipped int) error {
	const ready = "org_id = $1 AND status = 'ready' AND expires_at > now()"
	rows, err := tx.Query(ctx, "UPDATE org_export SET status = 'expired', replaced_by = $2 WHERE "+ready+` AND id <> $2
		AND id <> (SELECT id FROM org_export WHERE `+ready+` ORDER BY skipped_recordings, id = $2 DESC, expires_at DESC, id DESC LIMIT 1)
		RETURNING id, store, skipped_recordings`, a.Org, a.ExportID)
	if err != nil {
		return fmt.Errorf("orglife: export: replace older: %w", err)
	}
	old, err := pgx.CollectRows(rows, pgx.RowToStructByPos[replacedExport])
	if err != nil {
		return fmt.Errorf("orglife: export: replace older: %w", err)
	}
	for _, x := range old {
		if err := auditExport(ctx, tx, ExportArgs{Org: a.Org, ExportID: x.ID}, "org_export.replaced",
			map[string]any{"replaced_by": a.ExportID, "skipped_recordings": x.Skipped, "new_skipped_recordings": skipped}); err != nil {
			return err
		}
	}
	return purgeReplaced(ctx, tx, a.Org, old)
}

// purgeReplaced queues the deletion of the objects of old. One that runs already
// takes the place of the job: what it does not see goes in the next hour.
func purgeReplaced(ctx context.Context, tx pgx.Tx, org uuid.UUID, old []replacedExport) error {
	purges := map[string]river.JobArgs{}
	for _, x := range old {
		var args river.JobArgs = PurgeArgs{}
		if strings.HasPrefix(x.Store, kindOwn) {
			args = PurgeOwnArgs{Org: org}
		}
		purges[args.Kind()] = args
	}
	for _, args := range purges {
		if _, err := river.ClientFromContext[pgx.Tx](ctx).InsertTx(ctx, tx, args, nil); err != nil {
			return fmt.Errorf("orglife: export: queue purge: %w", err)
		}
	}
	return nil
}
