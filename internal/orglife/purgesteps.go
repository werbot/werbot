package orglife

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/session/recstore"
)

// hooks lets every module remove what it keeps elsewhere, by its name. One that fails
// does not keep the others from their turn, but the purge from the next step, for as
// long as hooksFailed says; then the purge goes on without it. When all are done none is
// called again.
func (r *purgeRun) hooks(ctx context.Context) error {
	if r.report.HooksDone {
		return nil
	}
	var errs []error
	failing, left := map[string]hookFailures{}, map[string]map[string]any{}
	for module, hook := range r.deps.Hooks() {
		if left[module] == nil {
			left[module] = map[string]any{}
		}
		found, err := r.hook(ctx, hook)
		if err != nil {
			errs = append(errs, fmt.Errorf("module %q: %w", module, withoutRows(err)))
			row := r.report.HooksFailing[module]
			if r.now.Sub(row.Last) > hookPause {
				row.Since = r.now
			}
			row.Last = r.now
			failing[module] = row
			if len(found) == 0 { // the answer before stays, under what this run found
				found = map[string]any{}
				maps.Copy(found, r.report.ModulesLeft[module])
				maps.Copy(found, left[module])
			}
		}
		maps.Copy(left[module], found)
	}
	if errors.Is(ctx.Err(), context.Canceled) { // the server stops: no failure of a module
		return ctx.Err()
	}
	maps.DeleteFunc(left, func(_ string, named map[string]any) bool { return len(named) == 0 })
	r.report.HooksFailing, r.report.ModulesLeft = failing, left
	failed := slices.Sorted(maps.Keys(failing))
	if len(failed) > 0 {
		if err := r.hooksFailed(ctx, failed, errors.Join(errs...)); err != nil {
			return err
		}
	}
	r.report.HooksDone, r.report.HooksFailed = true, failed
	return nil
}

// hook calls one hook, for hookTimeout at most: one that does not end then goes on
// alone, and has failed.
func (r *purgeRun) hook(ctx context.Context, hook PurgeHook) (left map[string]any, err error) {
	ctx, cancel := context.WithTimeout(ctx, r.hookTimeout)
	defer cancel()
	type answer struct {
		left map[string]any
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		left, err := hook(ctx, r.org)
		done <- answer{left, err}
	}()
	select {
	case a := <-done:
		return a.left, a.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// hooksFailed stops the purge until each of the modules failed has only failed for
// HookRetryFor, and then audits that it goes on without them. A time in which nobody
// called them, such as that of a legal hold, does not count (hookPause). This time is for the
// hooks alone: whether a legal hold forbids the purge is asked before each step, for as
// long as it takes.
func (r *purgeRun) hooksFailed(ctx context.Context, failed []string, err error) error {
	var until time.Time
	for _, row := range r.report.HooksFailing {
		if end := row.Since.Add(HookRetryFor).UTC(); end.After(until) {
			until = end
		}
	}
	if !r.now.After(until) {
		return &hindrance{reason: hinderHook, err: fmt.Errorf("%w; while this lasts the purge waits until %s, then it goes on without %s",
			err, until.Format(time.RFC3339), strings.Join(failed, ", ")), data: map[string]any{"modules": failed, "waits_until": until}}
	}
	r.logger.ErrorContext(ctx, "the purge of an organization goes on without modules that failed for days; what they keep elsewhere stays",
		"org_id", r.org, "modules", failed, "err", err)
	return r.system(ctx, func(tx pgx.Tx) error {
		for _, module := range failed {
			if err := r.audit(ctx, tx, "organization.purge_hook_failed", map[string]any{"org_id": r.org, "name": r.name, "module": module}); err != nil {
				return err
			}
		}
		return nil
	})
}

// audit writes action to the audit log of the installation: that of the organization
// goes with it.
func (r *purgeRun) audit(ctx context.Context, tx pgx.Tx, action string, data map[string]any) error {
	return auditlog.Write(ctx, tx, auditlog.Event{ActorKind: "system", Action: action,
		TargetType: "organization", TargetID: r.org.String(), Data: data})
}

// objects deletes what the organization has in the storage of the installation,
// recordings and exports. A version that a lock keeps stays there for good, and does
// not stop the purge. last: the rows are gone.
func (r *purgeRun) objects(last bool) func(context.Context) error {
	return func(ctx context.Context) error {
		locked := 0
		err := r.eachPlace(ctx, func(b recstore.Bucket, prefix string) error {
			deleted, kept, err := b.DeletePrefix(ctx, prefix)
			r.report.Objects += deleted
			r.moved = r.moved || deleted > 0
			locked += kept
			return err
		})
		if err != nil {
			return &hindrance{reason: hinderStorage, err: err}
		}
		return r.looked(ctx, locked, last)
	}
}

// jobs deletes the jobs of the organization, those that wait and those that are over:
// their arguments name it, and what they ask for is gone.
func (r *purgeRun) jobs(ctx context.Context) error {
	return r.system(ctx, func(tx pgx.Tx) error { return r.deleteJobs(ctx, tx) })
}

// ofOrg selects the jobs of the organization $1, by the index of river_job.
const ofOrg = "args @> jsonb_build_object('org_id', $1::uuid::text)"

func (r *purgeRun) deleteJobs(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, "DELETE FROM river_job WHERE "+ofOrg+" AND state <> 'running'", r.org); err != nil {
		return fmt.Errorf("orglife: purge: jobs: %w", err)
	}
	return nil
}

// key destroys the data key: what it sealed cannot be read any more, wherever a copy
// of it lies. Since the purge began nobody can store a new one (orgkey). It goes alone in
// its transaction: with the sealed rows it would deadlock with a job that seals them
// anew.
func (r *purgeRun) key(ctx context.Context) error {
	err := r.system(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "DELETE FROM org_key WHERE org_id = $1", r.org)
		if err != nil {
			return fmt.Errorf("orglife: purge: key: %w", err)
		}
		if tag.RowsAffected() > 0 {
			r.logger.InfoContext(ctx, "the data key of an organization is destroyed", "org_id", r.org)
		}
		if _, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", pgnotify.OrgStateChanged, r.org.String()); err != nil {
			return fmt.Errorf("orglife: purge: notify: %w", err)
		}
		return nil
	})
	if err == nil {
		r.forget()
	}
	return err
}

// forget drops what this server keeps of the organization; the others do it when they
// hear of it.
func (r *purgeRun) forget() {
	r.stores.keys.Forget(r.org)
	r.stores.Forget(r.org)
}

// rows deletes the rows of the organization but for its members, who are needed when
// the last step deletes accounts, and for its legal holds: one that was set meanwhile
// has to be there for the look of the last step.
func (r *purgeRun) rows(ctx context.Context) error {
	n, err := PurgeTables(ctx, r.pool, r.org, "membership", moduleHolds)
	r.report.Rows += n
	r.moved = r.moved || n > 0
	return err
}
