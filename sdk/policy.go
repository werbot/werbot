package sdk

import (
	"context"
	"encoding/json"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The kinds of policy drafts: the object a PolicyDraft adds, replaces or deletes.
const (
	PolicyDraftCustom        = "custom_policy"
	PolicyDraftCommandRule   = "command_rule"
	PolicyDraftMFARule       = "mfa_rule"
	PolicyDraftResourceRules = "resource_rules"
	PolicyDraftBinding       = "binding"
)

// The operations of an AccessRequest.
const (
	OpConnect = "connect" // open a session: the first action of the resource type
	OpExec    = "exec"    // run a command: connect, then the exec action
	OpQuery   = "query"   // run a query: connect, then the query action
)

// The directions of a SimulationChange.
const (
	BecameAllowed      = "became_allowed"
	BecameDenied       = "became_denied"
	ObligationsChanged = "obligations_changed"
)

// PolicyDraft changes one policy object of an organization, for evaluation
// only: it is never stored. ID names the object (the resource for
// PolicyDraftResourceRules): an existing one is replaced, or removed with
// Delete, another is added. Spec is the protojson of the werbot.v1 create
// request of the kind (CreateCustomPolicyRequest, CreateCommandRuleRequest,
// CreateMFARuleRequest, SetResourceRulesRequest, CreateBindingRequest),
// checked as its create RPC checks it; Delete ignores Spec.
type PolicyDraft struct {
	Kind   string
	ID     uuid.UUID
	Delete bool
	Spec   json.RawMessage
}

// AccessRequest is an access request to decide: UserID (the sponsor of
// AgentID for an agent) on ResourceID with Op (Kind is the session kind;
// Command, Classes and DBName describe an exec or query) from IP at Time
// (zero: now). It is decided without a second factor or an approval.
type AccessRequest struct {
	UserID                    uuid.UUID
	AgentID, RunID            *uuid.UUID
	ResourceID                uuid.UUID
	Op, Kind, Command, DBName string
	Classes                   []string
	IP                        netip.Addr
	Time                      time.Time
}

// Decision answers an AccessRequest: the ids of the deciding policies, the
// obligations that would allow a deny (such as "mfa" or "approval") and the
// message of the first deciding forbid.
type Decision struct {
	Allow                bool
	Reasons, Obligations []string
	Message              string
}

// RecordedDecision is an access decision the core recorded: Source is
// "session.start" (an allowed session), "session.deny" (a refused attempt)
// or "query" (a query decided in a session); EventID is the id of its
// session, audit event or query event.
type RecordedDecision struct {
	Source, EventID string
	At              time.Time
	Allowed         bool
	Request         AccessRequest
}

// SimulationChange is a recorded decision whose Outcome the drafts change.
type SimulationChange struct {
	Direction     string
	Record        RecordedDecision
	Before, After Decision
}

// Simulation compares the recorded decisions of a window under the live
// policy and under the drafts. Evaluated counts the records decided again;
// Skipped those the policy does not decide alone (SFTP operations);
// Truncated tells that a source had more records than the core reads.
// Examples are the newest changes, at most 20 per direction, newest first.
type Simulation struct {
	Evaluated, Skipped                              int
	Truncated                                       bool
	BecameAllowed, BecameDenied, ObligationsChanged int
	Examples                                        []SimulationChange
}

// CustomPolicyInput is a custom Cedar policy a module creates: Name and
// Cedar as the CreateCustomPolicy RPC checks them. AuditData joins the data
// of the custom_policy.create audit event; the core keys name and enabled
// win over it.
type CustomPolicyInput struct {
	Name, Cedar string
	Enabled     bool
	AuditData   map[string]any
}

// Policy evaluates access requests against the policy of an organization,
// alone or with drafts applied, without writing; CreateCustom alone writes.
// Only the core implements Policy: a minor release may add methods to it.
type Policy interface {
	// Evaluate decides reqs (at most 200 000) in order under the live
	// policy of orgID with drafts (at most 20; none: the live policy)
	// applied. A resource outside the organization denies with
	// "resource_not_found", an op its type lacks with "unsupported_op". An
	// invalid draft, drafts naming users, teams or resources outside the
	// organization and drafts that do not compile are ErrInvalidArgument,
	// with the text of the cause (a Cedar error with its position).
	Evaluate(ctx context.Context, orgID uuid.UUID, drafts []PolicyDraft, reqs []AccessRequest) ([]Decision, error)
	// Simulate decides again the decisions orgID recorded in [from, to)
	// (at most 90 days; at most 40 000 per source, the newest) without and
	// with drafts and compares their Outcome. A longer or empty window is
	// ErrInvalidArgument; drafts fail as in Evaluate.
	Simulate(ctx context.Context, orgID uuid.UUID, drafts []PolicyDraft, from, to time.Time) (Simulation, error)
	// Schema is the Cedar schema custom policies are checked against.
	Schema() string
	// Validate checks cedar as the CreateCustomPolicy RPC checks a custom
	// policy text; a refusal is ErrInvalidArgument with the Cedar error and
	// its position.
	Validate(cedar string) error
	// CreateCustom adds the custom policy in to the caller's organization
	// in tx and audits custom_policy.create as the caller. The caller (in
	// ctx) is an owner or admin with a fresh second factor, as for the
	// CreateCustomPolicy RPC; a member, an agent token or a stale factor
	// is refused with a *connect.Error. Invalid input is
	// ErrInvalidArgument, a taken name ErrAlreadyExists; a refusal leaves
	// tx usable, and a rollback of tx removes the policy and its event.
	CreateCustom(ctx context.Context, tx pgx.Tx, in CustomPolicyInput) (uuid.UUID, error)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}

// Outcome is d as Simulation compares it: "allow", "deny", or
// "obligation:" and the sorted obligations joined by ",".
func Outcome(d Decision) string {
	switch {
	case d.Allow:
		return "allow"
	case len(d.Obligations) == 0:
		return "deny"
	}
	return "obligation:" + strings.Join(slices.Sorted(slices.Values(d.Obligations)), ",")
}
