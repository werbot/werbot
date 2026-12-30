package orglife

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/auditlog"
)

// Reasons of organization.purge_blocked.
const (
	hinderHold            = "legal_hold"
	hinderHoldsUnread     = "legal_holds_unreadable"
	hinderRetention       = "retention"
	hinderRetentionUnread = "retention_unreadable"
	hinderLastAdmin       = "last_admin_organization"
	hinderChildren        = "child_organizations"
	hinderNoOwner         = "no_other_owner"
	hinderLastAccount     = "last_account"
	hinderSigningKey      = "signing_key"
	hinderExport          = "export_running"
	hinderJobs            = "jobs_running"
	hinderTables          = "tables"
	hinderHook            = "module_hook"
	hinderStorage         = "storage"
	hinderFormer          = "former_storage"
	hinderOther           = "error"
)

const (
	// tellEvery is how often the same reason is told about one organization.
	tellEvery = 24 * time.Hour
	// postponed is how long a purge waits for what does not end by itself.
	postponed = 24 * time.Hour
)

// hindrance is what stands in the way of a purge.
type hindrance struct {
	reason string
	err    error // for the operator: it goes to the log
	// The next look: at until, after postponed, or in the next run.
	until    *time.Time
	postpone bool
	again    bool           // it ends by itself within minutes
	data     map[string]any // more for the event
}

func (h *hindrance) Error() string { return h.reason + ": " + h.err.Error() }

func (h *hindrance) Unwrap() error { return h.err }

// hindered notes why the purge did not get further, once in tellEvery for each
// reason: a line in the log and organization.purge_blocked in the audit log of the
// installation. One that was not noted, because the database fails, is only logged,
// in every run. again is what purge returns.
func (r *purgeRun) hindered(ctx context.Context, err error) (again bool) {
	h, ok := errors.AsType[*hindrance](err)
	if !ok {
		h = &hindrance{reason: hinderOther}
	}
	told, noteErr := r.note(ctx, h)
	if told || noteErr != nil {
		args := []any{"org_id", r.org, "reason", h.reason, "err", withoutRows(err)}
		if noteErr != nil {
			args = append(args, "note_err", withoutRows(noteErr))
		}
		r.logger.WarnContext(ctx, "the purge of an organization waits; this reason is logged once a day", args...)
	}
	return h.again
}

// note postpones the purge and audits its hindrance. told: it did audit it.
func (r *purgeRun) note(ctx context.Context, h *hindrance) (told bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, recordWait)
	defer cancel()
	err = r.system(ctx, func(tx pgx.Tx) error {
		var name string
		var started bool
		err := tx.QueryRow(ctx, `SELECT name, purge_started_at IS NOT NULL,
				coalesce((purge_report->'told'->>$2)::timestamptz <= now() - $3::interval, true)
			FROM organization WHERE id = $1 AND state = 'pending_deletion' AND purge_after <= now() FOR NO KEY UPDATE`, r.org, h.reason, tellEvery).
			Scan(&name, &started, &told)
		if errors.Is(err, pgx.ErrNoRows) { // restored meanwhile
			return nil
		}
		if err != nil {
			return err
		}
		if h.postpone || h.until != nil {
			if _, err := tx.Exec(ctx, "UPDATE organization SET purge_after = coalesce($2, now() + $3::interval) WHERE id = $1",
				r.org, h.until, postponed); err != nil {
				return err
			}
		}
		if !told {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE organization SET purge_report = coalesce(purge_report, '{}')
			|| jsonb_build_object('told', coalesce(purge_report->'told', '{}') || jsonb_build_object($2::text, now())) WHERE id = $1`, r.org, h.reason); err != nil {
			return err
		}
		data := map[string]any{"org_id": r.org, "name": name, "reason": h.reason, "purge_started": started}
		maps.Copy(data, h.data)
		return auditlog.Write(ctx, tx, auditlog.Event{ActorKind: "system", Action: "organization.purge_blocked",
			TargetType: "organization", TargetID: r.org.String(), Data: data})
	})
	if err != nil {
		return false, fmt.Errorf("orglife: purge: note: %w", err)
	}
	return told, nil
}
