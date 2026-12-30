package sdk

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// Limit is the key of a limit an organization's plan may set.
type Limit string

// Limit keys. The retention limits are in days.
const (
	LimitActiveHumans           Limit = "active_humans"
	LimitActiveAgents           Limit = "active_agents"
	LimitGatewayPools           Limit = "gateway_pools"
	LimitAuditRetentionDays     Limit = "audit_retention_days"
	LimitRecordingRetentionDays Limit = "recording_retention_days"
	LimitRelayConnections       Limit = "relay_connections"
	LimitOwnStorage             Limit = "own_storage"          // 0: no own recording bucket; 1: allowed
	LimitAPIRate                Limit = "api_rate"             // API requests per minute, at least 1
	LimitStatementTimeoutMS     Limit = "statement_timeout_ms" // time of one database statement of a request, at least 1000
	LimitChildOrganizations     Limit = "child_organizations"  // children of an MSP, in any state (Orgs.Create)
)

// PlanState is the state of an organization's plan.
type PlanState string

// Plan states. In a frozen plan settings cannot change; past_due and free do
// not freeze.
const (
	PlanActive  PlanState = "active"
	PlanPastDue PlanState = "past_due"
	PlanFrozen  PlanState = "frozen"
	PlanFree    PlanState = "free"
)

// Plan is what one organization may use.
//
// Host.Grant and Limits.Check ask the source for a plan that is not cached,
// which takes up to 2 s (Grant: also when ctx ends). Call both before you open
// a transaction, and never in a Host.Subscribe callback: that would hold up
// every notification of the server.
type Plan struct {
	Name string
	// Features are the features of the plan. A plan never grants one the
	// license does not. Nil means no feature.
	Features []Feature
	// Limits holds the limits of the plan; a missing key means no limit.
	// For a limit that counts, 0 allows none and a negative value counts as
	// 0. A retention limit below 1 day is ignored.
	Limits map[Limit]int64
	// State of the plan; empty acts as PlanActive.
	State PlanState
}

// OrgPlans is the source of organization plans. Modules implement OrgPlans:
// its method set is frozen in v1.
type OrgPlans interface {
	// Plan returns the plan of orgID. Calls may run at the same time and time
	// out after 2 s. The core calls it whether or not the module's feature is
	// granted and caches the answer until NOTIFY werbot_org_plan_changed
	// (payload: the organization id, or * for all), a license change or a
	// reconnect of the server's LISTEN connection. After an error the last
	// known plan applies; with none, the license protects, settings cannot
	// change and limits are not applied.
	//
	// Plan must return the state committed when it is called. The core drops
	// its cached plan before it runs Host.Subscribe and Host.OnLicenseChange
	// callbacks: an answer from a cache refreshed there can be an old plan,
	// which then stays until the next change. Read it from the database of the
	// server (Host.InOrg, Host.System), not from another service: a source that
	// hangs costs 2 s for each organization.
	//
	// Plan must return when ctx ends: a call that never returns keeps the last
	// known plan of that organization until the server restarts. Plan must not
	// call Host.Grant or Limits.Check, which may wait for it, nor
	// Limits.AuditRetention, which asks it again. The core logs only that a
	// source failed, not its error text: a source logs its own errors.
	Plan(ctx context.Context, orgID uuid.UUID) (Plan, error)
}

// UsageCounts counts the people and agents active in an organization: a member
// by an audited action or a started session of their own, an agent by its
// runs and what they do. A run counts its agent, not the sponsor.
type UsageCounts struct {
	Humans, Agents int64
}

// Usage reads who was active in an organization. Only the core implements
// Usage: a minor release may add methods to it.
type Usage interface {
	// Active counts the distinct people and agents of orgID active on the UTC
	// days of from through to, both included. Days older than 400 are deleted:
	// a period that reaches further back counts too few, without an error.
	// orgID need not be the caller's organization: authorize the caller first.
	Active(ctx context.Context, orgID uuid.UUID, from, to time.Time) (UsageCounts, error)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}

// Limits checks the limits of an organization. Only the core implements
// Limits: a minor release may add methods to it.
type Limits interface {
	// Check returns an error that is ErrLimitReached (errors.Is) when orgID
	// has no room under l for one more. On any other error refuse the
	// creation too. Check reserves nothing: calls at the same time can all
	// pass. A key that counts nothing returns nil. orgID need not be the
	// caller's organization: authorize the caller first.
	//
	// A limit never ends existing access. The retention limits do shorten how
	// long old audit events and recordings stay.
	Check(ctx context.Context, orgID uuid.UUID, l Limit) error
	// AuditRetention is how long audit and query events of orgID stay: the
	// shorter of the installation's setting (Host.AuditRetention) and the
	// plan; 0 keeps them for ever. While no plan is known it is an error, and
	// also when the plan changes during the call: put off what deletes or
	// reports. The last known plan does not count: every call asks the source,
	// which takes up to 2 s, so call it before you open a transaction and never
	// in a Host.Subscribe callback. A later change of the plan does not reach
	// you: work in several steps asks before each one. orgID need not be the
	// caller's organization: authorize the caller first.
	AuditRetention(ctx context.Context, orgID uuid.UUID) (time.Duration, error)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}

// ErrLimitReached is the error of a creation a plan limit refuses.
var ErrLimitReached = errors.New("plan limit reached")
