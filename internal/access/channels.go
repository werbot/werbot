package access

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/sdk"
)

// channelTextMax caps, in characters, the command, reason and comment a
// channel shows.
const channelTextMax = 500

// ChannelEvent is a notification of the approval channels about an
// approval: its kind (sdk.Notify*), the step it was sent for and whom to
// ping. It carries no text: the channel worker reads the approval when it
// runs (ChannelView). The event of a summary (channelSummary) has the
// requester instead of an approval and is for the one channel Channel.
type ChannelEvent struct {
	Kind       string
	OrgID      uuid.UUID
	ApprovalID uuid.UUID
	Step       int
	Recipients []uuid.UUID

	Channel     string
	RequesterID uuid.UUID
}

// ChannelQueue queues an event for the approval channels inside the
// caller's transaction.
type ChannelQueue interface {
	EnqueueTx(ctx context.Context, tx pgx.Tx, ev ChannelEvent) error
}

// channelEvent queues the event of kind about a for to in tx; without
// channels it does nothing.
func (s *Service) channelEvent(ctx context.Context, tx pgx.Tx, kind string, a Approval, to []uuid.UUID) error {
	if s.cfg.Channels == nil {
		return nil
	}
	return s.cfg.Channels.EnqueueTx(ctx, tx, ChannelEvent{Kind: kind, OrgID: a.OrgID, ApprovalID: a.ID, Step: a.Step, Recipients: to})
}

// pendingEvent tells the channels of a new approval a that is still
// pending: to whom its access_request mail goes and the approvers the
// hooks added to its step.
func (s *Service) pendingEvent(ctx context.Context, tx pgx.Tx, a Approval, to []member) error {
	if a.Status != StatusPending {
		return nil
	}
	ids := memberIDs(to)
	for _, u := range a.approvers {
		if u.Step == a.Step && !slices.Contains(ids, u.UserID) {
			ids = append(ids, u.UserID)
		}
	}
	return s.channelEvent(ctx, tx, sdk.NotifyApproval, a, ids)
}

// changeEvents tell the channels that a changed: a pending a pings to (the
// members of its new step), a denied or expired access request also tells
// its requester.
func (s *Service) changeEvents(ctx context.Context, tx pgx.Tx, a Approval, to []uuid.UUID) error {
	if err := s.channelEvent(ctx, tx, sdk.NotifyApproval, a, to); err != nil {
		return err
	}
	if a.Kind != KindAccess || (a.Status != StatusDenied && a.Status != StatusExpired) {
		return nil
	}
	return s.channelEvent(ctx, tx, sdk.NotifyDenial, a, []uuid.UUID{a.RequesterID})
}

// channelSummary tells the channel of in that requests of its requester wait: its approver, or
// the shared chat. The channel worker counts them when it sends (WaitingView).
func (s *Service) channelSummary(ctx context.Context, tx pgx.Tx, in SummaryMailArgs) error {
	var to []uuid.UUID
	if in.ApproverID != uuid.Nil {
		to = []uuid.UUID{in.ApproverID}
	}
	return s.cfg.Channels.EnqueueTx(ctx, tx, ChannelEvent{Kind: sdk.NotifyRequestsWaiting, OrgID: in.Org, Recipients: to, Channel: in.Channel, RequesterID: in.RequesterID})
}

// memberIDs are the user ids of ms.
func memberIDs(ms []member) []uuid.UUID {
	var out []uuid.UUID
	for _, m := range ms {
		out = append(out, m.UserID)
	}
	return out
}

// ChannelView is an approval as a channel shows it now: whether it may be
// decided from a chat, its page and the title and text of a notification.
type ChannelView struct {
	Approval    sdk.Approval
	ChatApprove bool
	Title, Text string
	URL         string
}

// ChannelView reads approval id of orgID under the current policies and
// writes the notification of kind about it. A command is masked (Secrets,
// Mask, Maskers) outside the read transaction.
func (s *Service) ChannelView(ctx context.Context, orgID, id uuid.UUID, kind string) (ChannelView, error) {
	var a Approval
	var e evaluator
	err := s.tx(ctx, orgID, uuid.Nil, func(st *dbq.Queries, _ pgx.Tx) error {
		row, err := st.GetApproval(ctx, dbq.GetApprovalParams{ID: id, OrgID: orgID})
		if errors.Is(err, pgx.ErrNoRows) {
			return errApprovalNotFound
		}
		if err != nil {
			return err
		}
		a, e, err = s.load(ctx, st, orgID, row)
		return err
	})
	if err != nil {
		return ChannelView{}, err
	}
	v := ChannelView{Approval: a.sdk(), ChatApprove: chatApprove(e, a), URL: s.RequestURL(a.ID)}
	v.Title, v.Text, err = s.channelText(ctx, e, a, kind)
	return v, err
}

// WaitingView is the summary of the requests of requester in orgID that approver can decide
// now, or of all that wait when approver is uuid.Nil; none is ErrNotFound, and so is an
// organization that is not active, where nobody decides. Break-glass never waits
// (createApproved), so it is never among them.
func (s *Service) WaitingView(ctx context.Context, orgID, requester, approver uuid.UUID) (v ChannelView, err error) {
	err = s.tx(ctx, orgID, uuid.Nil, func(st *dbq.Queries, tx pgx.Tx) error {
		if err := orgstate.RequireActive(ctx, tx, orgID); errors.Is(err, apperr.ErrFailedPrecondition) {
			return errApprovalNotFound
		} else if err != nil {
			return err
		}
		e, err := s.evaluator(ctx, st, orgID)
		if err != nil {
			return err
		}
		open, err := waiting(ctx, st, e, SummaryMailArgs{Org: orgID, RequesterID: requester, ApproverID: approver})
		if err != nil {
			return err
		}
		if len(open) == 0 {
			return errApprovalNotFound
		}
		who, waits := open[0].RequesterLogin, "you"
		if approver == uuid.Nil {
			waits = "a decision"
		}
		v = ChannelView{URL: s.cfg.WebURL + "/activity/requests?tab=to_approve", Title: "Requests of " + who,
			Text: fmt.Sprintf("Requests of %s that wait for %s: %d. Decide them in Werbot. No break-glass access is among them: each has a message of its own.",
				who, waits, len(open))}
		return nil
	})
	return v, err
}

// channelText is the title and text of the notification of kind about a.
func (s *Service) channelText(ctx context.Context, e evaluator, a Approval, kind string) (title, text string, err error) {
	who, res := e.members[a.RequesterID].Login, e.resourceText(a)
	switch {
	case kind == sdk.NotifyDenial:
		return "Request " + a.Status, strings.TrimSpace(fmt.Sprintf("Your request for %s was %s. %s", res, a.Status, clip(a.Comment))), nil
	case kind == sdk.NotifyBreakGlass:
		return "Break-glass access", fmt.Sprintf("%s took break-glass access to %s for %s. Reason: %s", who, res,
			formatDuration(a.Duration), clip(a.Reason)), nil
	case a.Kind == KindCommand:
		cmd, err := s.maskCommand(ctx, a)
		return "Command approval", fmt.Sprintf("%s wants to run on %s: %s", who, res, cmd), err
	case a.Kind == KindPlan:
		return "Plan approval", fmt.Sprintf("%s wants to run a plan of %d steps on %s", who, len(a.Steps),
			s.planMail(e, a)["resource"]), nil
	}
	return "Access request", fmt.Sprintf("%s requests access to %s for %s. Reason: %s", who, res, formatDuration(a.Duration),
		clip(a.Reason)), nil
}

// maskCommand is the command of a with the secrets of its resource and the
// known patterns masked, cut to channelTextMax characters; without
// masking configured it refuses.
func (s *Service) maskCommand(ctx context.Context, a Approval) (string, error) {
	if s.cfg.Mask == nil || s.cfg.Secrets == nil {
		return "", errNoMasker
	}
	var resources []uuid.UUID
	if a.ResourceID != nil {
		resources = []uuid.UUID{*a.ResourceID}
	}
	secrets, err := s.cfg.Secrets.Secrets(ctx, a.OrgID, resources)
	if err != nil {
		return "", err
	}
	text, err := s.maskText(ctx, a.OrgID, a.Command, secrets)
	return clip(text), err
}

// clipped ends a text that clip cut: who decides from a chat has not read all of it.
const clipped = "… (cut, open the request)"

// clip cuts s to channelTextMax characters and says so.
func clip(s string) string {
	if r := []rune(s); len(r) > channelTextMax {
		return string(r[:channelTextMax]) + clipped
	}
	return s
}
