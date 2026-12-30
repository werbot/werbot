package sdk

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// MailTemplate is a module email: Subject is a text/template, HTML an
// html/template defining "content" inside the core layout. Both fail on a
// missing key.
type MailTemplate struct {
	Subject, HTML string
}

// Mail is an email of a module to To and to the members of OrgID with one of
// ToRoles (owner, admin, member), each address once, at most 50. Template is
// a key of the module's MailTemplates.
type Mail struct {
	OrgID    uuid.UUID
	To       []string
	ToRoles  []string
	Template string
	Data     map[string]string
}

// AuditEvent is an audit record of a module. OrgID uuid.Nil is stored as no
// organization; ActorUserID nil makes the actor the system; Data must
// marshal to a JSON object (or be nil).
//
// An event with ActorUserID marks that member active in OrgID (Usage), which
// counts for plan limits and the license: set it only for an act of that
// person, never for background work on their behalf. The Data key
// support_request_id is reserved: an event with it marks nobody.
//
// The event has the client address of the request. HideIP leaves it out: for an
// event in OrgID that somebody outside of that organization caused. The address
// stays in the audit log of the installation, in an event of its own without OrgID.
type AuditEvent struct {
	OrgID       uuid.UUID
	ActorUserID *uuid.UUID
	Action      string
	TargetType  string
	TargetID    string
	Data        any
	HideIP      bool
}

// Jobs runs module jobs on the module queue ee_<Name>. Kinds start with "<Name>.".
type Jobs interface {
	// AddWorker registers fn for kind. Call it only from Init.
	AddWorker(kind string, fn func(ctx context.Context, args json.RawMessage) error)
	// AddCleanupWorker is AddWorker for a job that cleans up: it also runs
	// for an organization whose plan lacks the module, in every state of the
	// plan. The license must still grant the module. An AddWorker job waits
	// for the plan instead. fn undoes or repairs what the module left outside
	// of the database (a lock on an object, an account at a vendor) and
	// brings nothing new into it. Host.Grant can be empty there. A job that
	// fails is tried again and dropped after its last attempt
	// (InsertOpts.MaxAttempts, 25 by default): what it did not clean up by
	// then stays. Call it only from Init.
	AddCleanupWorker(kind string, fn func(ctx context.Context, args json.RawMessage) error)
	// Periodic enqueues kind with args when the background of the module
	// starts (startup or a new grant), then every interval. Call it only from
	// Init.
	Periodic(kind string, every time.Duration, args any)
	// Insert enqueues kind with args in tx. The JSON of args names the
	// job's organization in the key "org_id" (a non-nil uuid): the worker
	// runs in it (WithOrg). Only a kind of Periodic, which runs over the
	// whole installation, may go without it; any other is refused with
	// "sdk: job args without org".
	Insert(ctx context.Context, tx pgx.Tx, kind string, args any, opts InsertOpts) error
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}

// InsertOpts tunes Jobs.Insert; zero values keep the queue defaults.
type InsertOpts struct {
	ScheduledAt time.Time
	MaxAttempts int
	// Priority orders the jobs that wait on the module queue: 1, which 0
	// also means, runs first and 4 last. Another number is refused with
	// "sdk: job priority must be 0 to 4".
	Priority int
}

// Leader runs work on one server of the cluster at a time.
type Leader interface {
	// Run registers fn and returns at once. Call it only from Init.
	Run(ctx context.Context, fn func(ctx context.Context) error)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}

// Metrics registers module metrics on the server's /metrics. labels are
// name, value pairs.
type Metrics interface {
	Counter(name, help string, labels ...string) Counter
	Gauge(name, help string, labels ...string) Gauge
	Histogram(name, help string, buckets []float64, labels ...string) Histogram
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}

// Counter is a monotonic metric.
type Counter interface {
	Inc()
	Add(n uint64)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}

// Gauge is a metric that goes up and down.
type Gauge interface {
	Set(v int64)
	Add(d int64)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}

// Histogram counts observations in buckets.
type Histogram interface {
	Observe(v float64)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}
