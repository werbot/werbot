package modules

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/sdk"
)

// notifyAttempts is MaxAttempts of a notify.channel job.
const notifyAttempts = 10

// channel is an approval channel and the module that added it.
type channel struct {
	ch sdk.ApprovalChannel
	m  *module
}

// NotifyChannelArgs is the notify.channel job: one notification for one
// channel. A notification about an approval carries only its organization,
// kind and recipients, with the approval and the step it was sent for; the
// worker reads the rest when it runs, so no text of the approval is stored
// in the job. Org is N.OrgID, the organization the job runs in
// (tenancy.Middleware).
type NotifyChannelArgs struct {
	Org        uuid.UUID        `json:"org_id"`
	Channel    string           `json:"channel"`
	N          sdk.Notification `json:"n"`
	ApprovalID *uuid.UUID       `json:"approval_id,omitempty"`
	Step       int              `json:"step"`
	// RequesterID is whose requests a summary (sdk.NotifyRequestsWaiting) is about: the worker
	// counts them when it runs.
	RequesterID *uuid.UUID `json:"requester_id,omitempty"`
}

// Kind implements river.JobArgs.
func (NotifyChannelArgs) Kind() string { return "notify.channel" }

// EnqueueChannels queues n in tx for every channel whose feature the license
// enforces, on the queue of the channel's module; with no such channel it
// queues nothing. It does not ask the plan of n.OrgID, whose source may need a
// connection while tx holds one: the worker does.
func (h *Host) EnqueueChannels(ctx context.Context, tx pgx.Tx, n sdk.Notification) error {
	args := NotifyChannelArgs{Org: n.OrgID, N: n}
	if a := n.Approval; a != nil {
		args = NotifyChannelArgs{Org: n.OrgID, N: sdk.Notification{OrgID: n.OrgID, Kind: n.Kind, Recipients: n.Recipients}, ApprovalID: &a.ID, Step: a.Step}
	}
	for _, kind := range slices.Sorted(maps.Keys(h.channels)) {
		if err := h.enqueue(ctx, tx, kind, args); err != nil {
			return err
		}
	}
	return nil
}

// EnqueueChannel is EnqueueChannels of n, a summary of the requests of requester, for the
// channel kind alone; without that channel it queues nothing.
func (h *Host) EnqueueChannel(ctx context.Context, tx pgx.Tx, kind string, requester uuid.UUID, n sdk.Notification) error {
	if _, ok := h.channels[kind]; !ok {
		return nil
	}
	return h.enqueue(ctx, tx, kind, NotifyChannelArgs{Org: n.OrgID, N: n, RequesterID: &requester})
}

// enqueue queues args for the registered channel kind unless the license lacks its feature.
// Messages of approvals and their summaries, which can be many, go after all others, such as
// break-glass.
func (h *Host) enqueue(ctx context.Context, tx pgx.Tx, kind string, args NotifyChannelArgs) error {
	c := h.channels[kind]
	if !c.m.License(c.ch.Feature()).Enforce {
		return nil
	}
	client := c.m.bg.client.Load()
	if client == nil {
		return errors.New("modules: EnqueueChannels before the server started")
	}
	args.Channel = kind
	opts := &river.InsertOpts{Queue: c.m.queue(), MaxAttempts: notifyAttempts}
	if args.N.Kind == sdk.NotifyApproval || args.N.Kind == sdk.NotifyRequestsWaiting {
		opts.Priority = 2
	}
	_, err := client.InsertTx(ctx, tx, args, opts)
	return err
}

// NotifyChannels is EnqueueChannels of n without an approval: a module's
// notification never makes the worker read one.
func (m *module) NotifyChannels(ctx context.Context, tx pgx.Tx, n sdk.Notification) error {
	n.Approval = nil
	return m.host.EnqueueChannels(ctx, tx, n)
}

// channelWorker delivers notify.channel jobs.
type channelWorker struct {
	river.WorkerDefaults[NotifyChannelArgs]
	h *Host
}

// Work delivers the notification of job to its channel: a channel that is
// not registered, an approval that is gone or a summary of nothing cancels the
// job, a channel whose feature is not enforced in the organization drops it. That of a
// blocked organization waits. An error or a panic of the channel fails the job, so River
// retries.
func (w *channelWorker) Work(ctx context.Context, job *river.Job[NotifyChannelArgs]) error {
	kind := job.Args.Channel
	c, ok := w.h.channels[kind]
	if !ok {
		return river.JobCancel(fmt.Errorf("approval channel %q is not registered", kind))
	}
	if err := orgstate.HoldWhileBlocked(ctx, w.h.cfg.Pool, job.Args.N.OrgID); err != nil {
		return err
	}
	if !c.m.Grant(ctx, job.Args.N.OrgID, c.ch.Feature()).Enforce {
		w.count(kind, "dropped")
		return nil
	}
	n, err := w.notification(ctx, job.Args)
	if errors.Is(err, apperr.ErrNotFound) {
		w.count(kind, "dropped")
		return river.JobCancel(err)
	}
	if err == nil {
		err = c.notify(ctx, n)
	}
	if err != nil {
		c.m.logger.Error("approval channel notify", "channel", kind, "err", err)
		w.count(kind, "error")
		return err
	}
	w.count(kind, "ok")
	return nil
}

// notification is the notification of args as of now: one about an
// approval gets the approval, its status, texts, page and whether chat may
// decide it; it pings its recipients only while the approval is pending at
// the step it was sent for. A summary gets the requests that wait.
func (w *channelWorker) notification(ctx context.Context, args NotifyChannelArgs) (sdk.Notification, error) {
	n := args.N
	if args.RequesterID != nil {
		approver := uuid.Nil
		if len(n.Recipients) > 0 {
			approver = n.Recipients[0]
		}
		v, err := w.h.cfg.Access.WaitingView(ctx, n.OrgID, *args.RequesterID, approver)
		n.Title, n.Text, n.URL = v.Title, v.Text, v.URL
		return n, err
	}
	if args.ApprovalID == nil {
		return n, nil
	}
	v, err := w.h.cfg.Access.ChannelView(ctx, n.OrgID, *args.ApprovalID, n.Kind)
	if err != nil {
		return n, err
	}
	n.Approval, n.Status, n.ChatApprove, n.Title, n.Text, n.URL = &v.Approval, v.Approval.Status, v.ChatApprove, v.Title, v.Text, v.URL
	if n.Kind == sdk.NotifyApproval && (n.Status != sdk.ApprovalPending || v.Approval.Step != args.Step) {
		n.Recipients = nil
	}
	return n, nil
}

func (w *channelWorker) count(kind, result string) {
	w.h.cfg.Metrics.Counter("werbot_channel_notify_total", "Approval channel notifications by channel and result.",
		"channel", kind, "result", result).Inc()
}

// notify is Notify of the channel with a panic turned into an error.
func (c channel) notify(ctx context.Context, n sdk.Notification) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("approval channel %q panicked: %v", c.ch.Kind(), p)
		}
	}()
	_, err = c.ch.Notify(ctx, n)
	return err
}
