package system

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/internal/system/dbq"
)

const (
	// MailEvery is the shortest time between two mails of one kind.
	MailEvery = 7 * 24 * time.Hour
	// UsageWindow is how far back a person or an agent counts as active.
	UsageWindow = 30 * 24 * time.Hour
)

// licensePage is the web page the license mails link to.
const licensePage = "/settings/license"

// Check records the license state at now: a change is audited in every
// organization and reloads every replica. The instance admins (mail) hear of
// a change to warning, grace or expired, and again every MailEvery in warning
// or grace.
// No license, or one that does not verify, is left alone.
func (l *Licenses) Check(ctx context.Context) error {
	now := l.cfg.Now()
	return dbx.System(ctx, l.cfg.Pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
		row, p, err := l.lockLicense(ctx, tx)
		if err != nil || p == nil {
			return err
		}
		st := license.StateAt(p, now).Status
		changed := string(st) != row.State
		if changed {
			if err := recordState(ctx, tx, row, st); err != nil {
				return err
			}
		}
		if !expiryMailDue(st, changed, row.NotifiedAt, now) {
			return nil
		}
		data := map[string]string{"status": string(st), "expires_at": day(p.ExpiresAt),
			"grace_ends_at": day(p.ExpiresAt.Add(license.Grace)), "url": l.cfg.WebURL + licensePage}
		if err := l.mail(ctx, tx, "license_expiring", data); err != nil {
			return err
		}
		return dbq.New(tx).MarkLicenseNotified(ctx, now)
	})
}

// Usage counts the people and agents active within UsageWindow into the
// installation row. The instance admins (mail) hear of usage over a license
// limit at most once every MailEvery; access is never blocked.
func (l *Licenses) Usage(ctx context.Context) error {
	now := l.cfg.Now()
	return dbx.System(ctx, l.cfg.Pool, dbx.ReasonUsage, func(tx pgx.Tx) error {
		// installation before license, the lock order of Set and Delete
		u, err := dbq.New(tx).UpdateInstallationUsage(ctx, dbq.UpdateInstallationUsageParams{
			Since: now.Add(-UsageWindow), UsageAt: now})
		if err != nil {
			return err
		}
		row, p, err := l.lockLicense(ctx, tx)
		if err != nil || p == nil || !overLimit(p.Limits, u) || !mailDue(row.OverLimitNotifiedAt, now) {
			return err
		}
		data := map[string]string{"active_users": strconv.Itoa(int(u.ActiveUsers)), "limit_users": limitText(p.Limits.ActiveUsers),
			"active_agents": strconv.Itoa(int(u.ActiveAgents)), "limit_agents": limitText(p.Limits.ActiveAgents),
			"url": l.cfg.WebURL + licensePage}
		if err := l.mail(ctx, tx, "license_over_limit", data); err != nil {
			return err
		}
		return dbq.New(tx).MarkLicenseOverLimitNotified(ctx, now)
	})
}

// lockLicense locks the stored license and verifies it like Load. p is nil
// when no license is stored or the row does not verify.
func (l *Licenses) lockLicense(ctx context.Context, tx pgx.Tx) (row dbq.LockLicenseRow, p *license.Payload, err error) {
	q := dbq.New(tx)
	id, err := q.InstallationID(ctx)
	if err != nil {
		return row, nil, err
	}
	row, err = q.LockLicense(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, nil, nil
	}
	if err != nil {
		return row, nil, err
	}
	pl, err := l.verify(StoredLicense{Payload: row.Payload, Signature: row.Signature}, id)
	if err != nil {
		l.cfg.Logger.Error("license invalid", "err", err)
		return row, nil, nil
	}
	return row, &pl, nil
}

// recordState stores st, audits license.state in every organization and
// notifies every replica.
func recordState(ctx context.Context, tx pgx.Tx, row dbq.LockLicenseRow, st license.Status) error {
	q := dbq.New(tx)
	if err := q.SetLicenseState(ctx, string(st)); err != nil {
		return err
	}
	orgs, err := q.OrganizationIDs(ctx)
	if err != nil {
		return err
	}
	data := map[string]any{"from": row.State, "to": string(st), "license_id": row.ID}
	for _, org := range orgs {
		if err := auditlog.Write(ctx, tx, auditlog.Event{OrgID: &org, ActorKind: "system", Action: "license.state",
			TargetType: "license", TargetID: row.ID, Data: data}); err != nil {
			return err
		}
	}
	return q.NotifyLicenseChanged(ctx)
}

// mail queues template in tx to the enabled instance admins: it tells what
// GetFeatures hides from others. An installation without any mails its owners.
func (l *Licenses) mail(ctx context.Context, tx pgx.Tx, template string, data map[string]string) error {
	emails, err := dbq.New(tx).LicenseMailEmails(ctx)
	if err != nil {
		return err
	}
	for _, to := range emails {
		if err := l.cfg.Emails.EnqueueTx(ctx, tx, to, template, data); err != nil {
			return err
		}
	}
	return nil
}

// expiryMailDue reports whether a mail tells of the license state st.
func expiryMailDue(st license.Status, changed bool, last *time.Time, now time.Time) bool {
	switch st {
	case license.StatusWarning, license.StatusGrace:
		return changed || mailDue(last, now)
	case license.StatusExpired:
		return changed
	}
	return false
}

// mailDue reports whether MailEvery has passed since last (nil: never mailed).
func mailDue(last *time.Time, now time.Time) bool {
	return last == nil || !last.After(now.Add(-MailEvery))
}

// overLimit reports whether usage exceeds a limit; 0 is no limit.
func overLimit(lim license.Limits, u dbq.UpdateInstallationUsageRow) bool {
	return lim.ActiveUsers > 0 && int(u.ActiveUsers) > lim.ActiveUsers ||
		lim.ActiveAgents > 0 && int(u.ActiveAgents) > lim.ActiveAgents
}

func limitText(n int) string {
	if n == 0 {
		return "no limit"
	}
	return strconv.Itoa(n)
}

// day formats t as a UTC date for mails.
func day(t time.Time) string { return t.UTC().Format("2006-01-02") }

// LicenseCheckArgs is the daily license.check job.
type LicenseCheckArgs struct{}

// Kind implements river.JobArgs.
func (LicenseCheckArgs) Kind() string { return "license.check" }

// InsertOpts runs the job in the maintenance queue.
func (LicenseCheckArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance}
}

// LicenseUsageArgs is the daily license.usage job.
type LicenseUsageArgs struct{}

// Kind implements river.JobArgs.
func (LicenseUsageArgs) Kind() string { return "license.usage" }

// InsertOpts runs the job in the maintenance queue.
func (LicenseUsageArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance}
}

var licenseJobSchedule = river.PeriodicInterval(24 * time.Hour)

type licenseCheckWorker struct {
	river.WorkerDefaults[LicenseCheckArgs]
	l *Licenses
}

func (w *licenseCheckWorker) Work(ctx context.Context, _ *river.Job[LicenseCheckArgs]) error {
	return w.l.Check(ctx)
}

type licenseUsageWorker struct {
	river.WorkerDefaults[LicenseUsageArgs]
	l *Licenses
}

func (w *licenseUsageWorker) Work(ctx context.Context, _ *river.Job[LicenseUsageArgs]) error {
	return w.l.Usage(ctx)
}

// RegisterLicenseJobs adds the license.check and license.usage workers and
// returns their daily periodic jobs, run on start too, for jobs.NewClient.
func RegisterLicenseJobs(workers *river.Workers, l *Licenses) []*river.PeriodicJob {
	river.AddWorker(workers, &licenseCheckWorker{l: l})
	river.AddWorker(workers, &licenseUsageWorker{l: l})
	return []*river.PeriodicJob{
		river.NewPeriodicJob(licenseJobSchedule, func() (river.JobArgs, *river.InsertOpts) { return LicenseCheckArgs{}, nil },
			&river.PeriodicJobOpts{ID: "license.check", RunOnStart: true}),
		river.NewPeriodicJob(licenseJobSchedule, func() (river.JobArgs, *river.InsertOpts) { return LicenseUsageArgs{}, nil },
			&river.PeriodicJobOpts{ID: "license.usage", RunOnStart: true}),
	}
}
