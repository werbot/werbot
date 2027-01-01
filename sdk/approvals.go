package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Vote decisions and the sources of a vote the core reserves for itself.
const (
	VoteApprove = "approve"
	VoteDeny    = "deny"
	ViaUI       = "ui"
	ViaOnCall   = "oncall"
)

// Approval statuses a rule evaluates to; an approval may also be "canceled".
const (
	ApprovalPending  = "pending"
	ApprovalApproved = "approved"
	ApprovalDenied   = "denied"
	ApprovalExpired  = "expired"
)

var (
	// ErrNotEligible means the user may not vote on the current step (the
	// requester, a user who already voted, a disabled member, no right).
	ErrNotEligible = errors.New("sdk: not eligible to vote")
	// ErrNotPending means the approval is decided or past a deadline.
	ErrNotPending = errors.New("sdk: approval is not pending")
)

// Subjects names people directly and through teams.
type Subjects struct {
	Users, Teams []uuid.UUID
}

// Approval is an approval request as rules and hooks see it.
type Approval struct {
	ID, OrgID, RequesterUserID         uuid.UUID
	AgentRunID, PolicyID, ResourceID   *uuid.UUID
	Kind                               string
	Status                             string // pending, approved, denied, expired or canceled
	Step                               int
	StepDeadline, CreatedAt, ExpiresAt time.Time // zero StepDeadline: the step has no deadline
	Ticket                             string    // the ITSM ticket key of an access request; "" none
	Reason                             string
	// Title is "<login> requests access to <resource name | k=v,…>" for an
	// access request (the subject of its mail); "" for other kinds.
	Title string
	URL   string // the request in the web UI: <web URL>/activity/requests?id=<id>
	// PolicyIDs are, in OnCreate of an access request, every matching
	// policy in name order; in Get the approval's policy, or none.
	PolicyIDs []uuid.UUID
	// GrantsUntil is the latest end of the approval's unrevoked, unexpired
	// grants; nil: none.
	GrantsUntil *time.Time
	// Classes, ResourceLabels and RecentDenials are the facts the policy
	// context providers see; Get and View set them only while a provider is
	// active. Classes are the command classes of a command approval, the
	// union of the classes of the steps of a plan; nil for an access request.
	Classes    []string
	BreakGlass bool
	// ResourceLabels are the labels of the approval's resource, or its
	// label selector; a plan has one entry per step.
	ResourceLabels []map[string]string
	// RecentDenials counts the session.deny events of the requester (an
	// agent's sponsor) in the 24 hours before CreatedAt.
	RecentDenials int
	// Risk is the risk score (0–100) the policy context providers gave at
	// creation; it never changes. nil: not computed.
	Risk *int
}

// Vote is one person's decision on an approval.
type Vote struct {
	UserID                 uuid.UUID
	Step                   int // set by the core: the approval's current step
	Decision, Via, Comment string
	At                     time.Time
	// GrantUntil caps the grant of an approve vote that decides the
	// approval; zero: no limit. AddVote refuses it (ErrInvalidArgument) on
	// a vote that leaves the approval pending, so a grant never outlives it.
	GrantUntil time.Time
}

// Evaluation is a rule's verdict: the new status (pending to go on), the
// step, its deadline (zero: none) and the users to notify of the step.
type Evaluation struct {
	Status       string
	Step         int
	StepDeadline time.Time
	Notify       []uuid.UUID
}

// ApprovalRule decides approvals of policies that name it instead of the
// core rule (the first vote decides). Modules implement it: its method set
// is frozen in v1. An error, a panic or an invalid result denies the
// approval.
type ApprovalRule interface {
	// Name matches ValidRuleName; it is stored in approval_policy.rule.
	Name() string
	// Feature is a feature of the module; the rule is unavailable while it
	// is not enforced.
	Feature() Feature
	// Snapshot returns what Evaluate and Eligible need of the policy, taken
	// once at creation in the caller's tx (at most 64 KiB of JSON).
	Snapshot(ctx context.Context, tx pgx.Tx, orgID, policyID uuid.UUID) (json.RawMessage, error)
	// Evaluate decides a after its votes; it must not use the database.
	Evaluate(ctx context.Context, a Approval, snapshot json.RawMessage, votes []Vote, now time.Time) (Evaluation, error)
	// Eligible reports whether userID may vote on a's current step; it must
	// not use the database.
	Eligible(ctx context.Context, a Approval, snapshot json.RawMessage, userID uuid.UUID) (bool, error)
}

// ApprovalHook runs in the creation tx of every approval; an error rolls the
// creation back. A *connect.Error with code InvalidArgument,
// FailedPrecondition or Unavailable reaches the client as it is; any other
// error or a panic is logged and the client gets "approval hook failed".
// A transaction that OnCreate opens with ctx (Host.InOrg, InOrgReadOnly or System)
// commits on its own and does not wait for a connection of the server's pool: an
// organization has one at a time, those of System are one at a time for all
// organizations together, and after 5 s the error of Host reaches the client. Never
// open a second one of the same kind inside the first: it waits for the first.
// Title, URL and PolicyIDs are set for access requests only. Modules
// implement it: its method set is frozen in v1.
type ApprovalHook interface {
	OnCreate(ctx context.Context, tx pgx.Tx, a Approval) error
}

// Approvals are the core approval services a module may use. Only the core
// implements Approvals: a minor release may add methods to it.
type Approvals interface {
	// Decide votes as actorUserID with via (not ViaUI or ViaOnCall) on an
	// approval of the caller's organization (as in Get). It uses its own
	// connection: never call it from a hook or rule while the
	// core holds its tx; use AddVote there.
	Decide(ctx context.Context, approvalID, actorUserID uuid.UUID, decision, comment, via string) error
	// AddVote votes v as the system in tx, on an approval of tx's
	// organization; it uses no other connection. It refuses with
	// ErrNotEligible when the requester is no permanent member there.
	AddVote(ctx context.Context, tx pgx.Tx, approvalID uuid.UUID, v Vote) error
	// Get returns an approval of the caller's organization: the principal's
	// of ctx, else the one of Host.WithOrg or of the job; without one it
	// fails, another organization's approval is ErrNotFound. It uses its
	// own connection: never call it from a hook or rule while the core
	// holds its tx.
	Get(ctx context.Context, approvalID uuid.UUID) (Approval, error)
	// AddApprovers adds userIDs to the current step of the approval.
	AddApprovers(ctx context.Context, tx pgx.Tx, approvalID uuid.UUID, userIDs []uuid.UUID, source string) error
	// ResolveSubjects returns the enabled members of orgID that s names,
	// ascending and without duplicates; it skips anyone else.
	ResolveSubjects(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, s Subjects) ([]uuid.UUID, error)
	// SetPolicyRule sets the rule of a policy; "" removes it. The module
	// writes its audit event.
	SetPolicyRule(ctx context.Context, tx pgx.Tx, orgID, policyID uuid.UUID, rule string) error
	// RevokeGrants ends the unrevoked, unexpired grants of an approval of
	// the caller's organization (as in Get) now, each audited as
	// access.grant.revoke by the system with reason (at most 1024
	// characters) and source (matches ^[a-z]{1,16}$), and returns how many
	// it ended; a repeat ends none.
	// It uses its own connection: never call it from a hook or rule while
	// the core holds its tx.
	RevokeGrants(ctx context.Context, approvalID uuid.UUID, reason, source string) (int, error)
	// View returns an approval of the organization of the principal of ctx
	// as Get does, and whether the principal may decide it: the requester,
	// an approver, an owner or an admin sees it; anyone else gets
	// ErrNotFound.
	View(ctx context.Context, approvalID uuid.UUID) (a Approval, canDecide bool, err error)
	// Summarize queues in tx a NotifyRequestsWaiting about the approvals of the
	// requester of an approval of tx's organization, instead of a message of
	// their own: to approverID, or to the shared chat of the channel when it is
	// uuid.Nil. channel is the Kind of an ApprovalChannel. It goes within
	// minutes, one for all calls until then, and says how many approvals wait
	// at that moment; when none does, nothing goes.
	// An approval of another organization is ErrNotFound, a channel that no
	// module added ErrInvalidArgument.
	Summarize(ctx context.Context, tx pgx.Tx, approvalID, approverID uuid.UUID, channel string) error
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}

var ruleName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// ValidRuleName reports whether name may name an approval rule: it matches
// ^[a-z][a-z0-9_]{0,31}$ and is not "core".
func ValidRuleName(name string) bool { return name != "core" && ruleName.MatchString(name) }
