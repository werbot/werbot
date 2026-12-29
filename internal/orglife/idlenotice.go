package orglife

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/jobs"
)

const (
	idleNoticeKind = "orglife.idle_notice"
	// idleNoticeAction is the event of a letter that has left: the only proof of it.
	idleNoticeAction = "organization.idle_notice"
	// idleNoticeTries spreads the tries over about four hours, less than a day: a mail
	// server may take a letter only later.
	idleNoticeTries = 10
	// idleRecordWait bounds the note of a letter that has left, also when the time of the
	// job is over.
	idleRecordWait = 10 * time.Second
	// letterDay is how a letter writes a day.
	letterDay = "2 January 2006"
)

// IdleNoticeArgs is the orglife.idle_notice job: the letter to one owner.
type IdleNoticeArgs struct {
	Org  uuid.UUID `json:"org_id"`
	User uuid.UUID `json:"user_id"`
}

// Kind implements river.JobArgs.
func (IdleNoticeArgs) Kind() string { return idleNoticeKind }

// InsertOpts keeps one live job for each owner, behind every other email.
func (IdleNoticeArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueEmail, Priority: 4, MaxAttempts: idleNoticeTries, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: liveStates}}
}

type idleNoticeWorker struct {
	river.WorkerDefaults[IdleNoticeArgs]
	idle *Idle
}

// Work implements river.Worker.
func (w *idleNoticeWorker) Work(ctx context.Context, job *river.Job[IdleNoticeArgs]) error {
	return w.idle.notice(ctx, job.Args)
}

// warn queues the letter to each enabled owner of orgID.
func (i *Idle) warn(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	owners, err := ownersOf(ctx, tx, orgID)
	if err != nil {
		return err
	}
	letters := make([]river.InsertManyParams, len(owners))
	for n, o := range owners {
		letters[n].Args = IdleNoticeArgs{Org: orgID, User: o.ID}
	}
	if _, err := river.ClientFromContext[pgx.Tx](ctx).InsertManyTx(ctx, tx, letters); err != nil {
		return fmt.Errorf("orglife: idle: queue the letters: %w", err)
	}
	return nil
}

// notice sends the letter and records it once the mail server has accepted it. All is
// asked again before it, and the day in it counts from now: the job may have waited. No
// transaction is open while the mail server is asked. A crash before the record costs a
// second letter; without the record nothing is ever deleted.
func (i *Idle) notice(ctx context.Context, a IdleNoticeArgs) error {
	if i.deps.Send == nil || !i.deps.Cloud() {
		return nil
	}
	var to, org string
	var until time.Time
	err := i.ready(ctx, a.Org, func(tx pgx.Tx, _ idleOrg) error {
		return tx.QueryRow(ctx, `SELECT u.email, o.name, now() + $3::interval
			FROM membership m JOIN users u ON u.id = m.user_id JOIN organization o ON o.id = m.org_id
			WHERE m.org_id = $1 AND m.user_id = $2 AND m.role = 'owner' AND m.disabled_at IS NULL
				AND NOT EXISTS (SELECT 1 FROM audit_event e WHERE e.org_id = $1 AND e.action = $4
					AND e.created_at > now() - $5::interval AND e.data->>'user_id' = $2::uuid::text)`,
			a.Org, a.User, IdleNotice, idleNoticeAction, idleMemory).Scan(&to, &org, &until)
	})
	if errors.Is(err, errNotIdle) || errors.Is(err, errOrgNotFound) || errors.Is(err, pgx.ErrNoRows) {
		return nil // used again, gone, no owner any more, or told already
	}
	if err != nil {
		return err
	}
	day := until.UTC().Format(letterDay)
	if err := i.deps.Send(ctx, to, "org_idle_notice", map[string]string{"org": org, "until": day, "url": i.deps.WebURL}); err != nil {
		return fmt.Errorf("orglife: idle: send the letter: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), idleRecordWait)
	defer cancel()
	return i.life.system(ctx, func(tx pgx.Tx) error {
		return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &a.Org, ActorKind: "system", Action: idleNoticeAction,
			TargetType: "organization", TargetID: a.Org.String(), Data: map[string]any{"user_id": a.User, "until": until.UTC().Format(time.DateOnly)}})
	})
}

// tellDeleted queues the email about the deletion of o to each enabled owner.
func (i *Idle) tellDeleted(ctx context.Context, tx pgx.Tx, o lockedOrg, purgeAfter time.Time) error {
	owners, err := ownersOf(ctx, tx, o.id)
	if err != nil {
		return err
	}
	data := map[string]string{"org": o.name, "before": purgeAfter.UTC().Format(letterDay), "url": i.deps.WebURL}
	for _, to := range owners {
		if err := i.deps.Emails.EnqueueTx(ctx, tx, to.Email, "org_idle_deleted", data); err != nil {
			return fmt.Errorf("orglife: idle: queue the email about the deletion: %w", err)
		}
	}
	return nil
}

// orgOwner is an enabled owner.
type orgOwner struct {
	ID    uuid.UUID
	Email string
}

func ownersOf(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) ([]orgOwner, error) {
	rows, _ := tx.Query(ctx, `SELECT u.id, u.email FROM membership m JOIN users u ON u.id = m.user_id
		WHERE m.org_id = $1 AND m.role = 'owner' AND m.disabled_at IS NULL ORDER BY u.id`, orgID)
	owners, err := pgx.CollectRows(rows, pgx.RowToStructByPos[orgOwner])
	if err != nil {
		return nil, fmt.Errorf("orglife: idle: look for the owners: %w", err)
	}
	return owners, nil
}
