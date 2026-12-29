package orglife

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/session/recstore"
)

// begin asks everything that forbids the purge and sets purge_started_at, after
// which nothing brings the organization back; a purge that began before is asked the
// same but for the exports and the retention, which it has passed. What cannot be
// read forbids it too. The answers that a transaction must not wait for come before
// it, all others under its locks: installation, organization, the rest. The legal
// holds are asked on both sides.
func (r *purgeRun) begin(ctx context.Context) error {
	byDefault, err := r.answers(ctx)
	if err != nil {
		return err
	}
	return r.system(ctx, func(tx pgx.Tx) error {
		started, err := r.lock(ctx, tx)
		if err == nil {
			err = r.purgeable(ctx, tx)
		}
		if err == nil && !started {
			err = r.over(ctx, tx, byDefault)
		}
		if err == nil {
			err = r.notHeld(ctx, in(tx))
		}
		if err == nil {
			err = r.places(ctx, tx, started)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE organization SET purge_started_at = coalesce(purge_started_at, now()), purge_report = $2 WHERE id = $1", r.org, r.report); err != nil {
			return fmt.Errorf("orglife: purge: begin: %w", err)
		}
		if started {
			return nil
		}
		r.logger.InfoContext(ctx, "the purge of an organization begins", "org_id", r.org)
		return notifyState(ctx, tx, r.org)
	})
}

// answers asks what lies outside the database: the legal holds, how long the storage
// of the installation locks what it gets, and whether it can be listed.
func (r *purgeRun) answers(ctx context.Context) (byDefault time.Duration, err error) {
	if err := r.notHeld(ctx, r.system); err != nil {
		return 0, err
	}
	if byDefault, err = r.stores.installRetention(ctx); err != nil {
		return 0, &hindrance{reason: hinderRetentionUnread, err: err}
	}
	if err := r.listable(ctx); err != nil {
		return 0, &hindrance{reason: hinderStorage, err: err}
	}
	return byDefault, nil
}

// lock locks the installation and the organization, and reads what the run needs. The
// row is FOR UPDATE: no key, no job of a row and no legal hold is being added to the
// organization then. started: the purge has begun.
func (r *purgeRun) lock(ctx context.Context, tx pgx.Tx) (started bool, err error) {
	if err := orgstate.LockInstallation(ctx, tx); err != nil {
		return false, err
	}
	var report []byte
	err = tx.QueryRow(ctx, `SELECT name, purge_started_at IS NOT NULL, purge_report, now()
		FROM organization WHERE id = $1 AND state = 'pending_deletion' AND purge_after <= now() FOR UPDATE`, r.org).
		Scan(&r.name, &started, &report, &r.now)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, errNotDue
	}
	if err != nil {
		return false, fmt.Errorf("orglife: purge: lock organization: %w", err)
	}
	r.report, err = decodeReport(report)
	return started, err
}

// purgeable refuses what no purge may touch, and one that would stop half way: when
// the catalog has a table whose rows nobody decided about (PurgeOrder), or one that
// keeps accounts from being deleted.
func (r *purgeRun) purgeable(ctx context.Context, tx pgx.Tx) error {
	switch err := deletable(ctx, tx, r.org); {
	case errors.Is(err, errHasChildren):
		return &hindrance{reason: hinderChildren, err: err, postpone: true}
	case errors.Is(err, errSigningKey):
		return &hindrance{reason: hinderSigningKey, err: err, postpone: true}
	case errors.Is(err, errLastOfAdmin):
		return &hindrance{reason: hinderLastAdmin, err: err, postpone: true}
	case errors.Is(err, errNoOtherOwner):
		return &hindrance{reason: hinderNoOwner, err: err, postpone: true}
	case err != nil:
		return err
	}
	batches, last, err := PurgeOrder(ctx, tx)
	if err != nil {
		return &hindrance{reason: hinderTables, err: err}
	}
	r.tables = slices.Concat(batches, last)
	var keeps string
	if err := tx.QueryRow(ctx, `SELECT coalesce(string_agg(DISTINCT conrelid::regclass::text, ', '), '') FROM pg_constraint
		WHERE contype = 'f' AND confrelid = 'users'::regclass AND confdeltype IN ('a', 'r')`).Scan(&keeps); err != nil {
		return fmt.Errorf("orglife: purge: look for what keeps accounts: %w", err)
	}
	if keeps != "" {
		return &hindrance{reason: hinderTables, err: fmt.Errorf("orglife: purge: foreign keys of %s keep accounts from being deleted", keeps)}
	}
	return nil
}

// over refuses while the storage must keep a recording or an export is being made. An
// attempt of an export can outlive its row, as withObject says.
func (r *purgeRun) over(ctx context.Context, tx pgx.Tx, byDefault time.Duration) error {
	until, err := keptUntil(ctx, tx, r.org, byDefault)
	if err != nil {
		return err
	}
	var kept, exporting bool
	if err := tx.QueryRow(ctx, `SELECT coalesce($2::timestamptz > now(), false), EXISTS (SELECT 1 FROM org_export e WHERE org_id = $1
			AND (status IN ('pending', 'running') OR failure_code = $3 AND EXISTS (SELECT 1 FROM `+jobOfExport+` AND j.attempted_at > now() - $4::interval)))`,
		r.org, until, failInterrupted, (*Exports)(nil).Timeout(nil)).Scan(&kept, &exporting); err != nil {
		return fmt.Errorf("orglife: purge: look for exports: %w", err)
	}
	switch {
	case kept:
		return &hindrance{reason: hinderRetention, err: fmt.Errorf("orglife: purge: recordings are kept until %s", until), until: until}
	case exporting:
		return &hindrance{reason: hinderExport, err: errors.New("orglife: purge: an export of the organization is not over")}
	}
	return nil
}

// notHeld refuses while the organization has a legal hold, and while the holds cannot
// be read.
func (r *purgeRun) notHeld(ctx context.Context, system inSystem) error {
	switch held, err := heldNow(ctx, system, r.deps.Holds, r.holdsWait, r.org); {
	case err != nil:
		return &hindrance{reason: hinderHoldsUnread, err: err}
	case held:
		return &hindrance{reason: hinderHold, err: errHeld, postpone: true}
	}
	return nil
}

// listable asks both listings of the storage of the installation, as checkList does:
// it deletes where nothing is. Each needs a right of its own, and without them a purge
// would stop at its objects.
func (r *purgeRun) listable(ctx context.Context) error {
	return r.eachPlace(ctx, func(b recstore.Bucket, prefix string) error {
		return r.stores.within(ctx, func(ctx context.Context) error {
			_, _, err := b.DeletePrefix(ctx, prefix+uuid.NewString()+"/")
			return err
		})
	})
}

// eachPlace calls do with the two places of the organization in the storage of the
// installation: sealed objects, and those of v1.2.0. The bucket of a customer is
// refused, whoever says that it is that of the installation.
func (r *purgeRun) eachPlace(ctx context.Context, do func(b recstore.Bucket, prefix string) error) error {
	kind := r.stores.installKind
	if r.org == uuid.Nil || strings.HasPrefix(kind, kindOwn) {
		return errors.New("orglife: purge: no organization or no storage of the installation")
	}
	for _, encVersion := range []int16{1, 0} {
		b, err := r.stores.Bucket(ctx, r.org, kind, encVersion)
		if err == nil {
			err = do(b, r.org.String()+"/")
		}
		if err != nil {
			return err
		}
	}
	return nil
}
