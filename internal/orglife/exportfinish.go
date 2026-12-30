package orglife

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/dbx"
)

// errBucketWent means that the own bucket with the new archive was removed or replaced
// before the export was ready.
var errBucketWent = errors.New("orglife: export: the own bucket is not the one that is set any more")

// finish makes the export ready and replaces the older ones with it. An error can
// mean that it is, so nothing is deleted after one but errExportGone and
// errBucketWent.
//
// It takes the exports in the order of the deletion of a user (lockReplaced). That order
// can still differ: an export is written while such a deletion runs, or the table is so
// large that the database begins to read it in the middle. When the database ends this
// transaction because of that, the whole of it is undone, and it is made once more: a
// new attempt would write the archive again.
func (e *Exports) finish(ctx context.Context, a ExportArgs, t *exportTarget, size int64, skipped int) error {
	err := e.makeReady(ctx, a, t, size, skipped)
	if refused, ok := errors.AsType[*pgconn.PgError](err); ok && refused.Code == "40P01" { // deadlock
		err = e.makeReady(ctx, a, t, size, skipped)
	}
	return err
}

func (e *Exports) makeReady(ctx context.Context, a ExportArgs, t *exportTarget, size int64, skipped int) error {
	return dbx.InOrg(ctx, e.pool, a.Org, uuid.Nil, func(tx pgx.Tx) error {
		// First, as in a start: of two exports that end at once the second sees the first.
		if _, err := tx.Exec(ctx, "SELECT FROM organization WHERE id = $1 FOR NO KEY UPDATE", a.Org); err != nil {
			return fmt.Errorf("orglife: lock organization: %w", err)
		}
		own, err := ownPlace(ctx, tx, a.Org)
		if err != nil {
			return err
		}
		locked, err := lockReplaced(ctx, tx, a, skipped, own, t.keyID)
		if err != nil {
			return err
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
		if own, err = ownPlace(ctx, tx, a.Org); err != nil { // again: the locks can have taken a while
			return err
		}
		if strings.HasPrefix(t.kind, kindOwn) && t.kind != own {
			return errBucketWent
		}
		if err := auditExport(ctx, tx, a, "org_export.ready", map[string]any{"bytes": size, "skipped_recordings": skipped, "complete": skipped == 0}); err != nil {
			return err
		}
		return replaceOlder(ctx, tx, a, skipped, locked)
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

// lockReplaced locks a and the exports that it replaces once it is ready, and returns
// their ids. Those are the ready exports of the organization before their time but for
// the one that skipped the fewest recordings, when a skipped more. So an export that
// misses recordings never takes the place of a more complete one, and an organization
// keeps two archives of a key at most.
//
// One that is sealed with another key than keyID, that of a, is neither counted nor
// expired, wherever it lies: a lost key can come back, and a deletion cannot be
// undone. It goes when its time is over, as any other.
//
// The most complete one has no such place in an own bucket that is not own, the one
// that is set: nobody can open it any more. The storage of the installation counts
// always, as for the purge: its setting can come back. The caller holds the lock of
// the organization.
//
// The order is that of the rows in the table. The foreign key of requested_by has no
// index, so the deletion of a user reads the whole table, row by row, and takes the exports
// of the user in that order too: one of the two waits, and holds nothing that the other
// one needs.
func lockReplaced(ctx context.Context, tx pgx.Tx, a ExportArgs, skipped int, own, keyID string) ([]uuid.UUID, error) {
	const ready = "org_id = $1 AND status = 'ready' AND expires_at > now() AND enc_key = $4"
	rows, err := tx.Query(ctx, "SELECT id FROM org_export WHERE org_id = $1 AND (id = $2 OR "+ready+`
		AND id IS DISTINCT FROM (SELECT id FROM org_export WHERE `+ready+` AND (store IN ('fs', 's3') OR store = $3) AND skipped_recordings < $5
			ORDER BY skipped_recordings, expires_at DESC, id DESC LIMIT 1))
		ORDER BY ctid FOR NO KEY UPDATE`, a.Org, a.ExportID, own, keyID, skipped)
	if err != nil {
		return nil, fmt.Errorf("orglife: export: lock older: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("orglife: export: lock older: %w", err)
	}
	return ids, nil
}

// replaceOlder expires the exports of locked but for a, which became ready in tx. The
// caller has seen that a can be opened.
func replaceOlder(ctx context.Context, tx pgx.Tx, a ExportArgs, skipped int, locked []uuid.UUID) error {
	rows, err := tx.Query(ctx, `UPDATE org_export SET status = 'expired', replaced_by = $2 WHERE org_id = $1 AND id = ANY($3) AND id <> $2
		RETURNING id, store, skipped_recordings`, a.Org, a.ExportID, locked)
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

// ownPlace is the store of what lies in the own bucket that org has set, "" without
// one. It asks the settings alone, in tx: whether the bucket answers, or its secret
// opens, says nothing about what is in it.
func ownPlace(ctx context.Context, tx pgx.Tx, org uuid.UUID) (string, error) {
	var s StorageSettings
	err := tx.QueryRow(ctx, "SELECT "+settingsColumns+" FROM org_storage WHERE org_id = $1", org).Scan(s.fields()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("orglife: export: read the own bucket: %w", err)
	}
	return s.place(), nil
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
