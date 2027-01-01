package inventory

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
)

// HostExpiryNotice is how long before expiry owners and admins hear of a
// host certificate that was not renewed.
const HostExpiryNotice = 7 * 24 * time.Hour

// NotifyExpiring emails each owner and admin of an organization once per
// certificate about its live hosts expiring within HostExpiryNotice, and
// returns the number of hosts noticed. ssh_host.expiry_notice_for records
// the expiry a notice went out for, in the same transaction as the email
// jobs, so a rerun after a restart or a leader change sends nothing twice
// (G6).
func (h *Hosts) NotifyExpiring(ctx context.Context) (int, error) {
	var n int
	err := dbx.System(ctx, h.pool, dbx.ReasonMaintenance, func(tx pgx.Tx) error {
		st := newStore(tx)
		rows, err := st.LockExpiringSSHHosts(ctx, HostExpiryNotice.Seconds())
		if err != nil || len(rows) == 0 {
			return err
		}
		ids := make([]uuid.UUID, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
		}
		// rows come ordered by organization, then expiry
		for start := 0; start < len(rows); {
			end := start + 1
			for end < len(rows) && rows[end].OrgID == rows[start].OrgID {
				end++
			}
			if err := h.noticeOrg(ctx, st, tx, rows[start:end]); err != nil {
				return err
			}
			start = end
		}
		n = len(rows)
		return st.MarkSSHHostsNoticed(ctx, ids)
	})
	return n, err
}

// noticeOrg queues one host_cert_expiring email to each owner and admin of
// the organization of rows, earliest expiry first.
func (h *Hosts) noticeOrg(ctx context.Context, st *dbq.Queries, tx pgx.Tx, rows []dbq.LockExpiringSSHHostsRow) error {
	emails, err := st.OrgManagerEmails(ctx, rows[0].OrgID)
	if err != nil {
		return err
	}
	names := make([]string, len(rows))
	for i, r := range rows {
		names[i] = r.Hostname
	}
	data := map[string]string{"url": h.webURL + "/resources/hosts", "hosts": strings.Join(names, ", "),
		"expires_at": rows[0].CertExpiresAt.UTC().Format(time.RFC3339)}
	for _, to := range emails {
		if err := h.emails.EnqueueTx(ctx, tx, to, "host_cert_expiring", data); err != nil {
			return err
		}
	}
	return nil
}

// HostCertExpiryArgs is the hourly host_cert.expiry job.
type HostCertExpiryArgs struct{}

// Kind implements river.JobArgs.
func (HostCertExpiryArgs) Kind() string { return "host_cert.expiry" }

// InsertOpts runs the job in the maintenance queue.
func (HostCertExpiryArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance}
}

var (
	hostExpirySchedule = river.PeriodicInterval(time.Hour)
	hostExpiryJobOpts  = river.PeriodicJobOpts{ID: "host_cert.expiry", RunOnStart: true}
)

type hostExpiryWorker struct {
	river.WorkerDefaults[HostCertExpiryArgs]
	h *Hosts
}

func (w *hostExpiryWorker) Work(ctx context.Context, _ *river.Job[HostCertExpiryArgs]) error {
	_, err := w.h.NotifyExpiring(ctx)
	return err
}

// RegisterHostJobs adds the host_cert.expiry worker and returns its hourly
// periodic job, run on start too, for jobs.NewClient.
func RegisterHostJobs(workers *river.Workers, h *Hosts) []*river.PeriodicJob {
	river.AddWorker(workers, &hostExpiryWorker{h: h})
	opts := hostExpiryJobOpts
	return []*river.PeriodicJob{
		river.NewPeriodicJob(hostExpirySchedule,
			func() (river.JobArgs, *river.InsertOpts) { return HostCertExpiryArgs{}, nil }, &opts),
	}
}
