package orglife

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// failInterrupted is the org_export.failure_code of an export whose job is gone:
// its server crashed in the last attempt, or an operator cancelled it.
const failInterrupted = "interrupted"

// jobOfExport joins the jobs j of the export e.
const jobOfExport = `river_job j WHERE j.kind = 'orglife.export' AND j.args->>'org_id' = e.org_id::text AND j.args->>'export_id' = e.id::text`

// oldExports ends the exports that are over and deletes their objects.
type oldExports struct {
	pool   *pgxpool.Pool
	stores *Stores
	logger *slog.Logger
}

// storedExport is an export that is over and whose object is still stored.
type storedExport struct {
	ExportArgs
	store string
}

// purge goes through the exports of all organizations. The states come first, for
// every organization, so that a storage that does not answer keeps no export
// ready whose time is over.
func (p *oldExports) purge(ctx context.Context) error {
	orgs, err := p.orgs(ctx)
	if err != nil {
		return fmt.Errorf("orglife: purge: %w", withoutRows(err))
	}
	var stored []storedExport
	for _, org := range orgs {
		installed, err := p.settle(ctx, org)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			p.logger.WarnContext(ctx, "old exports of an organization cannot be purged now, the next hour tries again", "org_id", org, "err", withoutRows(err))
		}
		stored = append(stored, installed...)
	}
	return p.deleteObjects(ctx, stored)
}

// orgs are the organizations with an export that is not over or has to go, in an
// order that changes.
func (p *oldExports) orgs(ctx context.Context) (orgs []uuid.UUID, err error) {
	err = dbx.System(ctx, p.pool, dbx.ReasonPurge, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT org_id FROM org_export
			WHERE status IN ('pending', 'running') OR status = 'ready' AND expires_at <= now() OR status IN ('expired', 'failed') AND object_key IS NOT NULL
			GROUP BY org_id ORDER BY random()`)
		if err != nil {
			return err
		}
		orgs, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		return err
	})
	return orgs, err
}

// settle ends the exports of org whose time is over and those that lost their
// job, queues the deletion of objects in its own bucket and returns those that lie
// in the storage of the installation. A step that fails leaves the others alone.
func (p *oldExports) settle(ctx context.Context, org uuid.UUID) ([]storedExport, error) {
	expired := dbx.InOrg(ctx, p.pool, org, uuid.Nil, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "UPDATE org_export SET status = 'expired' WHERE org_id = $1 AND status = 'ready' AND expires_at <= now()", org)
		return err
	})
	lost := dbx.InOrg(ctx, p.pool, org, uuid.Nil, func(tx pgx.Tx) error { return p.failLost(ctx, tx, org) })
	installed, own, err := p.withObject(ctx, org)
	if len(own) > 0 {
		err = dbx.InOrg(ctx, p.pool, org, uuid.Nil, func(tx pgx.Tx) error {
			_, err := river.ClientFromContext[pgx.Tx](ctx).InsertTx(ctx, tx, PurgeOwnArgs{Org: org}, nil)
			return err
		})
	}
	return installed, errors.Join(expired, lost, err)
}

// failLost ends the exports of org that nobody will finish: no job for them can
// still run, in either queue. One statement sees row and jobs at one moment: a
// start writes both at once, a move replaces the job at once, and a job ends after
// its row.
func (p *oldExports) failLost(ctx context.Context, tx pgx.Tx, org uuid.UUID) error {
	rows, err := tx.Query(ctx, `SELECT id FROM org_export e WHERE org_id = $1 AND status IN ('pending', 'running')
		AND NOT EXISTS (SELECT 1 FROM `+jobOfExport+` AND j.state::text = ANY($2))`, org, liveStates)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	for _, id := range ids {
		ended, err := failExport(ctx, tx, ExportArgs{Org: org, ExportID: id}, failInterrupted)
		if err != nil {
			return err
		}
		if ended {
			p.logger.WarnContext(ctx, "organization export failed: its job is gone", "org_id", org, "export_id", id, "code", failInterrupted)
		}
	}
	return nil
}

// withObject returns the exports of org that are over and still have their object,
// those in the storage of the installation and those in own buckets apart. An
// attempt can outlive its job, when the leader is a server of 1.2 for one: until it
// must have ended the row keeps the place, so that an object stored late is found.
func (p *oldExports) withObject(ctx context.Context, org uuid.UUID) (installed, own []storedExport, err error) {
	err = dbx.InOrgReadOnly(ctx, p.pool, org, uuid.Nil, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, store FROM org_export e WHERE org_id = $1 AND status IN ('expired', 'failed') AND object_key IS NOT NULL
			AND (failure_code IS DISTINCT FROM $2 OR NOT EXISTS (SELECT 1 FROM `+jobOfExport+` AND j.attempted_at > now() - $3::interval)) ORDER BY id`,
			org, failInterrupted, (*Exports)(nil).Timeout(nil))
		if err != nil {
			return err
		}
		e := storedExport{ExportArgs: ExportArgs{Org: org}}
		_, err = pgx.ForEachRow(rows, []any{&e.ExportID, &e.store}, func() error {
			if strings.HasPrefix(e.store, kindOwn) {
				own = append(own, e)
			} else {
				installed = append(installed, e)
			}
			return nil
		})
		return err
	})
	return installed, own, err
}

// deleteObjects deletes the objects of stored. What stays, because of an error or
// a lock, keeps its place in the row for the next hour; one line of the log tells
// about all of them.
func (p *oldExports) deleteObjects(ctx context.Context, stored []storedExport) error {
	var left, locked int
	var first []any
	for i, e := range stored {
		if ctx.Err() != nil {
			left += len(stored) - i
			break
		}
		n, err := p.deleteObject(ctx, e)
		if err == nil && n == 0 {
			continue
		}
		if left++; left == 1 {
			first = []any{"org_id", e.Org, "export_id", e.ExportID, "err", withoutRows(err)}
		}
		locked += n
	}
	if left > 0 {
		p.logger.WarnContext(ctx, "objects of old exports stay in their storage, the next hour tries again",
			append([]any{"exports", left, "locked_versions", locked}, first...)...)
	}
	return ctx.Err()
}

// deleteObject deletes what is stored for e, every version, and then forgets the
// place. locked > 0 or an error: something may be left, and the place stays. Only
// a storage that is not configured any more keeps its object for good. Settings or
// a key that cannot be read do not mean that.
func (p *oldExports) deleteObject(ctx context.Context, e storedExport) (locked int, err error) {
	b, err := p.stores.Bucket(ctx, e.Org, e.store, 1)
	removed := errors.Is(err, apperr.ErrUnavailable)
	if err == nil {
		_, locked, err = b.DeletePrefix(ctx, exportPrefix(e.ExportArgs))
	}
	if err != nil && !removed || locked > 0 {
		return locked, err
	}
	err = dbx.InOrg(ctx, p.pool, e.Org, uuid.Nil, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "UPDATE org_export SET object_key = NULL WHERE org_id = $1 AND id = $2 AND status IN ('expired', 'failed')", e.Org, e.ExportID)
		return err
	})
	if err == nil && removed {
		p.logger.WarnContext(ctx, "the storage of an old export is not configured any more and keeps its object",
			"org_id", e.Org, "export_id", e.ExportID, "store", e.store)
	}
	return 0, err
}
