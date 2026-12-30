package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// approvalPollInterval is how often a wait reads the approval status: the
// fallback for a decision the stream did not bring.
const approvalPollInterval = 15 * time.Second

// approvalRequest asks the approvers to allow one command; Reasons are the
// ids of the rules that asked for the approval, AgentRunID the run of an
// agent's command (uuid.Nil: a person's).
type approvalRequest struct {
	UserID, ResourceID, AgentRunID uuid.UUID
	Command                        string
	Classes, Reasons               []string
}

// approvalTicket is an approval: the page of the approvers, when it expires
// and its status, "approved" for an agent's command approved before.
type approvalTicket struct {
	ID, URL, Status string
	ExpiresAt       time.Time
}

// approvalOutcomes end a wait by the approval status; any other status waits on.
var approvalOutcomes = map[string]error{
	"approved": nil,
	"denied":   ErrApprovalDenied,
	"canceled": ErrApprovalDenied,
	"expired":  ErrApprovalTimeout,
}

// approvals wakes the waits for approval decisions, by approval id. The
// decision on the stream is a hint: the wait reads the status back.
type approvals struct {
	mu   sync.Mutex
	subs map[string]chan struct{}
}

// subscribe returns a channel that receives when a decision on id arrives,
// and the func that ends the subscription.
func (a *approvals) subscribe(id string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.subs == nil {
		a.subs = map[string]chan struct{}{}
	}
	a.subs[id] = ch
	return ch, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.subs[id] == ch {
			delete(a.subs, id)
		}
	}
}

// deliver wakes the wait for id without blocking; a decision nobody waits
// for, or one the wait has not taken yet, is dropped.
func (a *approvals) deliver(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	select {
	case a.subs[id] <- struct{}{}:
	default:
	}
}

// dispatch hands a control message of the stream to its waiter or hook.
func (c *tunnelClient) dispatch(msg *gatewayv1.ConnectResponse) {
	if d := msg.GetApprovalDecided(); d != nil {
		c.approvals.deliver(d.GetApprovalId())
	}
	if m := msg.GetMfaConfirmed(); m != nil {
		c.mfaWaits.deliver(m.GetChallengeId())
	}
	if o := msg.GetOpenStream(); o != nil {
		c.openStream(o)
	}
	if t := msg.GetTerminate(); t != nil {
		c.command("terminate", t.GetSessionId(), c.onTerminate)
	}
}

// SubscribeApproval wakes the returned channel when the stream brings a
// decision on approval id, until unsubscribe is called.
func (c *tunnelClient) SubscribeApproval(id string) (decided <-chan struct{}, unsubscribe func()) {
	return c.approvals.subscribe(id)
}

// approve asks the approvers for the command of req, which d denied with the
// approval obligation, showing them text, tells the user where to look and
// waits for the decision; an approval granted before needs no wait. An
// unreachable server is ErrNotReady; a refused request, one past the limit
// (ErrTooManyApprovals) or a denial refuses the command.
func (p *Pipeline) approve(ctx context.Context, req AccessRequest, d Decision, text string, notice io.Writer) error {
	t, err := p.ctl.RequestApproval(ctx, approvalRequest{UserID: req.User.ID, ResourceID: req.Resource.ID, AgentRunID: req.User.runID(),
		Command: text, Classes: req.Classes, Reasons: d.Reasons})
	switch {
	case unreachable(err):
		return controlErr(err)
	case errors.Is(err, ErrTooManyApprovals):
		return &CommandDeniedError{Err: ErrTooManyApprovals}
	case err != nil:
		p.log.Warn("approval: request refused", "user_id", req.User.ID, "resource_id", req.Resource.ID, "error", err)
		return &CommandDeniedError{Err: ErrApprovalDenied}
	}
	if err := p.wait(ctx, t, notice, req.User.runID() != uuid.Nil); !errors.Is(err, ErrApprovalDenied) {
		return err
	}
	return &CommandDeniedError{Err: ErrApprovalDenied, Message: d.Message, Reasons: d.Reasons}
}

// wait tells the user on notice where to look, waits for the decision on t
// and, once approved, says so on notice: a client then knows the command
// runs and is no longer waiting. An approval granted before (an agent
// asking again) needs no wait and no notice. An agent's wait ends at
// AgentHoldWait (hold).
func (p *Pipeline) wait(ctx context.Context, t approvalTicket, notice io.Writer, agent bool) error {
	if t.Status == "approved" {
		return nil
	}
	if notice != nil {
		_ = WaitNotice(notice, t.ID, t.URL, t.ExpiresAt.Sub(p.now()))
	}
	err := p.hold(ctx, t, agent)
	if err == nil && notice != nil {
		_, _ = io.WriteString(notice, ApprovedNotice)
	}
	return err
}

// AgentHoldWait is how long an agent's operation waits for its approval
// (QueryWait): then the gateway refuses it with the rerun text, and ssh_exec
// and db_query answer pending_approval (dbquery.PendingAfter).
const AgentHoldWait = 50 * time.Second

// ApprovalPendingError refuses an agent's command whose approval did not
// come within AgentHoldWait: the command never runs from this wait; the
// agent runs it again once approved, and the rerun reuses the approval.
type ApprovalPendingError struct{ ID, URL string }

func (e *ApprovalPendingError) Error() string {
	return "Approval required " + e.ID + ": " + e.URL + "; rerun after approval"
}

// approvalPending reports an Open error that is an ApprovalPendingError.
func approvalPending(err error) bool {
	_, ok := errors.AsType[*ApprovalPendingError](err)
	return ok
}

// hold waits for the decision on t; an agent's wait (agent) ends at
// AgentHoldWait with ApprovalPendingError. One decision ends it: approved
// before then, the command runs; a decision read in time keeps its outcome
// (a denial stays a denial); else it is refused and never runs.
func (p *Pipeline) hold(ctx context.Context, t approvalTicket, agent bool) error {
	if !agent {
		return p.awaitApproval(ctx, t)
	}
	hctx, cancel := context.WithTimeout(ctx, AgentHoldWait)
	defer cancel()
	err := p.awaitApproval(hctx, t)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return &ApprovalPendingError{ID: t.ID, URL: t.URL}
	}
	return err
}

// awaitApproval waits for the decision on t: a hint on the stream or every
// approvalPollInterval it reads the status; at ExpiresAt it reads it a last
// time. It returns nil once approved, ErrApprovalDenied, ErrApprovalTimeout,
// the context error when the client leaves and ErrNotReady when the gateway
// drains. A failed read is logged and the wait goes on.
func (p *Pipeline) awaitApproval(ctx context.Context, t approvalTicket) error {
	decided, unsubscribe := p.ctl.SubscribeApproval(t.ID)
	defer unsubscribe()
	poll := time.NewTicker(approvalPollInterval)
	defer poll.Stop()
	deadline := time.NewTimer(t.ExpiresAt.Sub(p.now()))
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.active.drained:
			return ErrNotReady
		case <-deadline.C:
			if p.approvalStatus(ctx, t.ID) == "approved" {
				return nil
			}
			return ErrApprovalTimeout
		case <-decided:
		case <-poll.C:
		}
		if err, done := approvalOutcomes[p.approvalStatus(ctx, t.ID)]; done {
			return err
		}
	}
}

// approvalStatus reads the status of approval id; "" when the read fails.
func (p *Pipeline) approvalStatus(ctx context.Context, id string) string {
	status, err := p.ctl.GetApproval(ctx, id)
	if err != nil {
		p.log.Warn("approval: status read failed, still waiting", "approval_id", id, "error", err)
	}
	return status
}

// ApprovedNotice tells the user an approval they waited for was granted.
const ApprovedNotice = "Approved\r\n"

// WaitNotice tells the user on w that approval id is awaited for d and
// where to approve it.
func WaitNotice(w io.Writer, id, url string, d time.Duration) error {
	_, err := fmt.Fprintf(w, "Waiting for approval %s, timeout %s\r\n%s\r\n", id, FormatWait(d), url)
	return err
}

// FormatWait is d to the second: whole minutes as "5m", else seconds as "90s".
func FormatWait(d time.Duration) string {
	d = d.Round(time.Second)
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return fmt.Sprintf("%ds", d/time.Second)
}
