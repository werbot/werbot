package sdk

import (
	"context"

	"github.com/google/uuid"
)

// Kinds of a Notification.
const (
	// NotifyApproval: an approval was created or changed its status or step.
	NotifyApproval = "approval"
	// NotifyBreakGlass: someone took break-glass access.
	NotifyBreakGlass = "break_glass"
	// NotifyAgentDangerous: an agent was denied a dangerous action.
	NotifyAgentDangerous = "agent_dangerous"
	// NotifyDenial: the requester's access request was denied or expired.
	NotifyDenial = "denial"
	// NotifyModeration: a moderated session waits for its moderators.
	NotifyModeration = "moderation"
	// NotifySupportAccess: an instance admin asks for support access to the
	// organization, or has started an emergency access. Only an owner decides, on
	// the page of URL: there is no Approval.
	NotifySupportAccess = "support_access"
	// NotifyRequestsWaiting: how many approvals of one requester wait for the
	// recipient, or without a recipient how many wait at all, for the shared
	// chat. Approvals.Summarize asks for it; there is no Approval.
	NotifyRequestsWaiting = "requests_waiting"
)

// ApprovalChannel delivers notifications to a chat (Slack, Teams,
// Telegram) and casts the votes its people give there through
// Approvals.Decide with Kind as via. Modules implement it: its method set
// is frozen in v1.
type ApprovalChannel interface {
	// Kind matches ^[a-z]{1,16}$ and is not ViaUI or ViaOnCall; it is the
	// via of the channel's votes.
	Kind() string
	// Feature is a feature of the module.
	Feature() Feature
	// Notify delivers n and returns the channel's reference of what it
	// sent. For NotifyApproval it brings the channel's earlier messages of
	// n.Approval in line with n.
	Notify(ctx context.Context, n Notification) (ref string, err error)
}

// Notification is what the core tells a channel.
type Notification struct {
	OrgID      uuid.UUID
	Kind       string    // NotifyApproval, NotifyBreakGlass, NotifyAgentDangerous, NotifyDenial, NotifyModeration, NotifySupportAccess or NotifyRequestsWaiting
	Approval   *Approval // the approval it is about; nil: none
	Recipients []uuid.UUID
	Title      string
	Text       string
	URL        string // the page of the approval (or of the session or request) in the web UI
	Status     string // the approval's status
	// ChatApprove reports whether the approval may be decided from a chat:
	// every manual policy that governs it (every step of a plan) allows it.
	ChatApprove bool
}
