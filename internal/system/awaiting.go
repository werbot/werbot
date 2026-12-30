package system

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/system/dbq"
)

// Awaiting is what a held server does as soon as the installation is confirmed.
type Awaiting struct {
	Emails, Jobs  int64 // in the queue; Jobs without the emails
	Passwords     int64 // resources that can get a new password, at most
	Deletions     []dbq.OrganizationsToDeleteRow
	Gateways      int64     // on other hosts
	GatewaysEnded int64     // of them, with a certificate that has ended
	GatewaysUntil time.Time // the first of the other certificates ends then; zero: there is none
}

// selectQueue and selectRotating are no sqlc queries: river_job is not in its schema.
// A rotation changes a password after the last session of the resource. One that is due
// begins with the first snapshot of its gateway, also when its job has already run.
const (
	selectQueue = `SELECT count(*) FILTER (WHERE kind = 'send_email'), count(*) FILTER (WHERE kind <> 'send_email')
		FROM river_job WHERE finalized_at IS NULL`

	selectRotating = `SELECT count(*) FROM public.ee_rotation_policy p WHERE p.enabled AND (
		EXISTS (SELECT 1 FROM session s WHERE s.org_id = p.org_id AND s.resource_id = p.resource_id AND s.ended_at IS NULL)
		OR EXISTS (SELECT 1 FROM public.ee_rotation e WHERE e.resource_id = p.resource_id AND e.org_id = p.org_id AND e.next_attempt_at IS NOT NULL)
		OR p.resource_id::text IN (SELECT args->>'resource_id' FROM river_job WHERE kind = 'rotation.retry' AND finalized_at IS NULL))`
)

// Awaiting counts what waits for the confirmation.
func (i Installation) Awaiting(ctx context.Context) (a Awaiting, err error) {
	err = dbx.System(ctx, i.Pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, selectQueue).Scan(&a.Emails, &a.Jobs); err != nil {
			return err
		}
		q := dbq.New(tx)
		if a.Deletions, err = q.OrganizationsToDelete(ctx); err != nil {
			return err
		}
		g, err := q.GatewaysLeft(ctx, dbq.GatewaysLeftParams{})
		a.Gateways, a.GatewaysEnded, a.GatewaysUntil = g.Total, g.Expired, untilOf(g)
		return err
	})
	if err != nil {
		return a, err
	}
	// The tables of the module rotation, in a transaction of its own: no module, or a table
	// that it has changed since, leaves the number out and keeps nobody from the command.
	if dbx.System(ctx, i.Pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, selectRotating).Scan(&a.Passwords)
	}) != nil {
		a.Passwords = 0
	}
	return a, nil
}
