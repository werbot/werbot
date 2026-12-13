package access

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// ApprovalKind tells what an approval lets through.
type ApprovalKind string

// Approval kinds.
const (
	KindAccess  ApprovalKind = "access"
	KindCommand ApprovalKind = "command"
	KindPlan    ApprovalKind = "plan" // the steps of one agent run, approved together
)

// Approval statuses.
const (
	StatusPending  = "pending"
	StatusApproved = "approved"
	StatusDenied   = "denied"
	StatusExpired  = "expired"
	StatusCanceled = "canceled"
)

// AgentApprovalReuse is how long an agent run's approved command stays
// approved when the agent asks for it again.
const AgentApprovalReuse = 10 * time.Minute

// Approval policy modes.
const (
	ModeManual = "manual"
	ModeAuto   = "auto"
)

// Selector picks resources by id or by labels: exactly one of the two.
type Selector struct {
	ResourceIDs []uuid.UUID       `json:"resource_ids,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

// Subjects names the users and teams a rule applies to, or all users or all agents.
type Subjects struct {
	Users     []uuid.UUID `json:"users,omitempty"`
	Teams     []uuid.UUID `json:"teams,omitempty"`
	AllUsers  bool        `json:"all_users,omitempty"`
	AllAgents bool        `json:"all_agents,omitempty"`
}

// ApprovalPolicy says who may request access to which resources, who approves, and for how long.
type ApprovalPolicy struct {
	ID, OrgID                           uuid.UUID
	Name                                string
	Selector                            Selector
	Requesters, Approvers               Subjects // approvers: users and teams only; empty: owner and admin
	Mode                                string   // ModeManual | ModeAuto
	MaxDuration                         time.Duration
	RequireReason, FourEyes, BreakGlass bool
	CreatedBy                           *uuid.UUID
	CreatedAt                           time.Time
	Rule                                string // the module approval rule of a manual policy; "" the core rule
	ChatApprove                         bool   // approvers may decide from a chat
	AutoCondition                       string // the Cedar auto-approval condition of a manual policy; "" none
	// SetRule is input of UpdateApprovalPolicy only: nil or the current rule
	// keeps the rule, "" removes it; a module sets any other value.
	SetRule *string
	// SetAutoCondition is input of UpdateApprovalPolicy only: nil keeps the
	// condition, "" removes it.
	SetAutoCondition *string
}

// Approval is an access request, a command approval or a plan.
type Approval struct {
	ID, OrgID, RequesterID                                  uuid.UUID
	Kind                                                    ApprovalKind
	AgentRunID, ResourceID, PolicyID, DecidedBy, InstanceID *uuid.UUID
	Selector                                                map[string]string
	Duration                                                time.Duration
	Command                                                 string
	CommandSHA256                                           []byte
	Classes                                                 []string
	Reason, Status, Comment                                 string
	BreakGlass                                              bool
	ExpiresAt, CreatedAt                                    time.Time
	DecidedAt                                               *time.Time
	Steps                                                   []PlanStep // KindPlan only
	Explanation                                             string     // the stored LLM explanation; "" none yet
	Step                                                    int        // the current step; the core rule has only step 0
	StepDeadline                                            *time.Time // the end of the current step; nil: none
	Rule                                                    string     // the module approval rule; "" the core rule
	Ticket                                                  string     // the ITSM ticket key of an access request; "" none
	RuleSnapshot                                            json.RawMessage
	Risk                                                    *int       // the risk modules computed at creation; nil: not computed
	Votes                                                   []Vote     // with views and decisions
	approvers                                               []stepUser // enabled members a module added, every step
	view                                                    sdkView    // for the creation hooks and Approvals.Get only
}

// Vote is one person's decision on an approval.
type Vote struct {
	UserID                 uuid.UUID
	Login                  string // "" once the user is deleted
	Step                   int
	Decision, Via, Comment string
	CreatedAt              time.Time
}

// stepUser is a user of one step of an approval.
type stepUser struct {
	UserID uuid.UUID
	Step   int
}

// CreateRequestInput asks for access to one resource or to the resources matching Selector.
type CreateRequestInput struct {
	ResourceID *uuid.UUID
	Selector   map[string]string
	Duration   time.Duration
	Reason     string
	BreakGlass bool
	Ticket     string // an ITSM ticket key; "" none
}

// CommandApprovalInput asks for approval of one command of a session.
type CommandApprovalInput struct {
	OrgID, UserID, ResourceID, InstanceID uuid.UUID
	AgentRunID                            *uuid.UUID
	Command                               string
	Classes, Reasons                      []string
}

// Grant is time-limited access of a user to one resource.
type Grant struct {
	ID, OrgID, UserID, ResourceID uuid.UUID
	ApprovalID                    *uuid.UUID
	ExpiresAt                     time.Time
	BreakGlass, NeedsReview       bool
}

// Lock denies access to a target until ExpiresAt (nil: until deleted).
type Lock struct {
	ID, OrgID  uuid.UUID
	TargetType string
	TargetID   *uuid.UUID
	Reason     string
	ExpiresAt  *time.Time
}
