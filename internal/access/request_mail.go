package access

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/rate"
)

// The requests of one person, by hand and by agents, mail one approver at most MailsAtOnce
// times within MailWindow. What comes after them is one mail at the end of each SummaryEvery,
// which says how many requests wait.
const (
	MailsAtOnce = 5
	MailWindow  = 10 * time.Minute
	// SummaryEvery is less than half the time that a command waits for its decision by
	// default, so that the summary after the next one is in time too.
	SummaryEvery = 2 * time.Minute
)

// mailJobOpts puts the jobs that decide about mails beside the mails, after the urgent ones: a
// mail server that hangs holds up nothing else with them.
func mailJobOpts() river.InsertOpts { return river.InsertOpts{Queue: jobs.QueueEmail, Priority: 2} }

// RequestMailArgs is the approval.mail job: it mails the approvers To about an approval that
// is still pending in Step. It carries no text: the worker reads the approval when it runs.
type RequestMailArgs struct {
	Org         uuid.UUID   `json:"org_id"`
	RequesterID uuid.UUID   `json:"requester_id"`
	ApprovalID  uuid.UUID   `json:"approval_id"`
	Step        int         `json:"step"`
	To          []uuid.UUID `json:"to"`
}

// Kind implements river.JobArgs.
func (RequestMailArgs) Kind() string { return "approval.mail" }

// InsertOpts runs the job in the email queue.
func (RequestMailArgs) InsertOpts() river.InsertOpts { return mailJobOpts() }

// SummaryMailArgs is the approval.mail_summary job: at Until it tells an approver how many
// requests of a requester wait. There is one job for each Until. With a Channel the approval
// channel of that kind tells it instead of a mail, and without an approver its shared chat.
type SummaryMailArgs struct {
	Org         uuid.UUID `json:"org_id"`
	RequesterID uuid.UUID `json:"requester_id"`
	ApproverID  uuid.UUID `json:"approver_id"`
	Until       time.Time `json:"until"`
	Channel     string    `json:"channel,omitempty"`
}

// Kind implements river.JobArgs.
func (SummaryMailArgs) Kind() string { return "approval.mail_summary" }

// InsertOpts runs the job once, at Until: in the email queue, or for a channel in the default
// one, where a mail server that hangs does not hold it up.
func (a SummaryMailArgs) InsertOpts() river.InsertOpts {
	opts := mailJobOpts()
	if a.Channel != "" {
		opts.Queue = jobs.QueueDefault
	}
	opts.ScheduledAt, opts.UniqueOpts = a.Until, river.UniqueOpts{ByArgs: true}
	return opts
}

// mailRequest queues the access_request email about pending a to the members to; with Jobs
// they are gathered (RequestMailArgs), without it each of them goes at once.
func (s *Service) mailRequest(ctx context.Context, tx pgx.Tx, e evaluator, a Approval, to []member) error {
	if s.cfg.Jobs == nil {
		return s.mail(ctx, tx, to, "access_request", s.pendingMail(e, a))
	}
	if len(to) == 0 {
		return nil
	}
	_, err := s.cfg.Jobs.InsertTx(ctx, tx, RequestMailArgs{Org: a.OrgID, RequesterID: a.RequesterID, ApprovalID: a.ID, Step: a.Step, To: memberIDs(to)}, nil)
	return err
}

type requestMailWorker struct {
	river.WorkerDefaults[RequestMailArgs]
	s *Service
}

// Work counts one mail for each approver and queues it, or the summary for those who have had
// MailsAtOnce. An attempt that fails after the count leaves more to the summary, never less.
// The mails of a blocked organization wait.
func (w *requestMailWorker) Work(ctx context.Context, job *river.Job[RequestMailArgs]) error {
	in, s := job.Args, w.s
	if err := orgstate.HoldWhileBlocked(ctx, s.pool, in.Org); err != nil {
		return err
	}
	var now, later []uuid.UUID
	for _, id := range in.To {
		ok, err := rate.Allow(ctx, s.pool, "approval_mail:"+in.Org.String()+":"+in.RequesterID.String()+":"+id.String(), MailsAtOnce, MailWindow)
		switch {
		case err != nil:
			return err
		case ok:
			now = append(now, id)
		default:
			later = append(later, id)
		}
	}
	return completing(ctx, s, in.Org, job, func(st *dbq.Queries, tx pgx.Tx) error {
		for _, id := range later {
			if err := s.summarize(ctx, tx, SummaryMailArgs{Org: in.Org, RequesterID: in.RequesterID, ApproverID: id}); err != nil {
				return err
			}
		}
		return s.mailApprovers(ctx, st, tx, in, now)
	})
}

// summarize queues the summary of in for the end of the SummaryEvery that runs. When that one
// has gone already, because the clock of its server is ahead, it is the next one: what was
// asked for after it is not in it.
func (s *Service) summarize(ctx context.Context, tx pgx.Tx, in SummaryMailArgs) error {
	in.Until = time.Now().UTC().Truncate(SummaryEvery)
	for {
		in.Until = in.Until.Add(SummaryEvery)
		res, err := s.cfg.Jobs.InsertTx(ctx, tx, in, nil)
		if err != nil {
			return err
		}
		if st := res.Job.State; st != rivertype.JobStateRunning && st != rivertype.JobStateCompleted {
			return nil
		}
	}
}

// Summarize leaves the requests of the requester of an approval of the organization of tx to
// a summary (summaryMailWorker) in channel, for approverID or, when it is uuid.Nil, for the
// shared chat.
func (x sdkApprovals) Summarize(ctx context.Context, tx pgx.Tx, approvalID, approverID uuid.UUID, channel string) error {
	if !x.s.reg.channels[channel] {
		return sdkErr(invalid("unknown approval channel %q", channel))
	}
	st := newStore(tx)
	org, err := txOrg(ctx, st, approvalID)
	if err != nil {
		return sdkErr(err)
	}
	row, err := st.GetApproval(ctx, dbq.GetApprovalParams{ID: approvalID, OrgID: org})
	if err != nil {
		return err
	}
	return x.s.summarize(ctx, tx, SummaryMailArgs{Org: org, RequesterID: row.RequesterUserID, ApproverID: approverID, Channel: channel})
}

// completing runs fn and completes job in one transaction of org, so that what fn queues is
// queued once.
func completing[T river.JobArgs](ctx context.Context, s *Service, org uuid.UUID, job *river.Job[T], fn func(*dbq.Queries, pgx.Tx) error) error {
	return s.tx(ctx, org, uuid.Nil, func(st *dbq.Queries, tx pgx.Tx) error {
		if err := fn(st, tx); err != nil {
			return err
		}
		_, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, tx, job)
		return err
	})
}

// mailApprovers mails those of to who can still decide, when the approval of in still waits in
// its step.
func (s *Service) mailApprovers(ctx context.Context, st *dbq.Queries, tx pgx.Tx, in RequestMailArgs, to []uuid.UUID) error {
	if len(to) == 0 {
		return nil
	}
	row, err := st.GetApproval(ctx, dbq.GetApprovalParams{ID: in.ApprovalID, OrgID: in.Org})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	a, e, err := s.load(ctx, st, in.Org, row)
	if err != nil || !decidable(a, time.Now()) || a.Step != in.Step {
		return err
	}
	var members []member
	for _, id := range to {
		if m, ok := e.members[id]; ok && e.canDecide(a, id) {
			members = append(members, m)
		}
	}
	return s.mail(ctx, tx, members, "access_request", s.pendingMail(e, a))
}

// waiting are the requests that the approver of in can decide now, or for a shared chat all
// that wait.
func waiting(ctx context.Context, st *dbq.Queries, e evaluator, in SummaryMailArgs) ([]RequestView, error) {
	rows, err := st.ListApprovals(ctx, dbq.ListApprovalsParams{OrgID: in.Org, RequesterUserID: &in.RequesterID, Status: StatusPending})
	if err != nil {
		return nil, err
	}
	return views(ctx, st, e, in.Org, rows, in.ApproverID, func(v RequestView) bool {
		return v.CanDecide || in.ApproverID == uuid.Nil && decidable(v.Approval, time.Now())
	})
}

type summaryMailWorker struct {
	river.WorkerDefaults[SummaryMailArgs]
	s *Service
}

// Work sends the number of the requests that wait; none, no message. The summary of a
// blocked organization waits.
func (w *summaryMailWorker) Work(ctx context.Context, job *river.Job[SummaryMailArgs]) error {
	in, s := job.Args, w.s
	if err := orgstate.HoldWhileBlocked(ctx, s.pool, in.Org); err != nil {
		return err
	}
	return completing(ctx, s, in.Org, job, func(st *dbq.Queries, tx pgx.Tx) error {
		e, err := s.evaluator(ctx, st, in.Org)
		if err != nil {
			return err
		}
		open, err := waiting(ctx, st, e, in)
		if err != nil || len(open) == 0 {
			return err
		}
		if in.Channel != "" {
			return s.channelSummary(ctx, tx, in)
		}
		return s.emails.EnqueueTx(ctx, tx, e.members[in.ApproverID].Email, "access_requests_waiting", map[string]string{
			"requester": open[0].RequesterLogin, "count": strconv.Itoa(len(open)), "url": s.cfg.WebURL + "/activity/requests?tab=to_approve"})
	})
}
