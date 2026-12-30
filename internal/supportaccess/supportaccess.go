// Package supportaccess lets an instance admin work in an organization of somebody
// else for a short time, and an admin of a parent organization in a child of it
// (EnterMSP): the request, the temporary membership that an owner's approval, an emergency
// or the standing consent of an owner gives, and what the owners are told about it.
package supportaccess

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

const (
	// DecisionTTL is how long an owner can decide about a request.
	DecisionTTL = 12 * time.Hour
	// MinDuration is the shortest access.
	MinDuration = 15 * time.Minute
	// MaxDuration is the longest access that an owner approves, or allows an MSP in advance.
	MaxDuration = 4 * time.Hour
	// MaxEmergency is the longest emergency access.
	MaxEmergency = time.Hour
	// RequestLimit is how many requests a person makes to one organization within
	// RequestWindow: each one writes to every owner.
	RequestLimit = 5
	// RequestWindow is the window of RequestLimit.
	RequestWindow = time.Hour
	// MSPApprovalAfter is how long after an owner has denied a request of the parent
	// organization or revoked an access of it every entry needs an approval again.
	MSPApprovalAfter = 24 * time.Hour
)

// The statuses of a request that this package tells apart. The others are its ends:
// denied and expired. statusRevoked and statusEnded are also why the membership of an access
// is disabled that an owner or the person has ended (EndMember).
const (
	statusPending = "pending"
	statusActive  = "active"
	statusRevoked = "revoked"
	statusEnded   = "ended"
)

// The refusals of a request, of its start and of its end. An organization that is being deleted
// is orgstate.ErrPendingDeletion or orgstate.ErrPurging; a suspended one is no refusal.
// ErrEmergencyUsed and ErrEmergencyDenied come with the time from which an emergency
// access is possible again.
var (
	ErrNotPending        = fmt.Errorf("request is not pending: %w", apperr.ErrFailedPrecondition)
	ErrNotActive         = fmt.Errorf("access is not active: %w", apperr.ErrFailedPrecondition)
	ErrNotAdmin          = fmt.Errorf("requester is no longer an instance admin: %w", apperr.ErrFailedPrecondition)
	ErrNotParentAdmin    = fmt.Errorf("requester is no longer an admin of the parent organization: %w", apperr.ErrFailedPrecondition)
	ErrNoOwnOrg          = fmt.Errorf("requester needs an enabled membership in an organization of their own that is neither blocked nor being deleted, and no disabled membership in any: %w", apperr.ErrFailedPrecondition)
	ErrAlreadyMember     = fmt.Errorf("already a member of the organization: %w", apperr.ErrFailedPrecondition)
	ErrOpenRequest       = fmt.Errorf("support request already open: %w", apperr.ErrAlreadyExists)
	ErrEmergencyDisabled = fmt.Errorf("emergency support access is disabled: %w", apperr.ErrFailedPrecondition)
	ErrEmergencyUsed     = fmt.Errorf("emergency support access was already used in the last 24 hours: %w", apperr.ErrFailedPrecondition)
	ErrEmergencyDenied   = fmt.Errorf("support access was denied in the last 24 hours: %w", apperr.ErrFailedPrecondition)
	ErrNoMailDelivery    = fmt.Errorf("email delivery is not configured: %w", apperr.ErrFailedPrecondition)
	ErrNoOwner           = fmt.Errorf("no enabled owner to notify: %w", apperr.ErrFailedPrecondition)
	ErrNoMFAFactor       = fmt.Errorf("mfa factor required for support access: %w", apperr.ErrFailedPrecondition)
	ErrTooManyRequests   = fmt.Errorf("too many support requests: %w", apperr.ErrResourceExhausted)
)

// Identity keeps the temporary membership (*identity.Service). Both work in the
// caller's tx, which runs as werbot_system.
type Identity interface {
	AddSupportMember(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, role string, expiresAt time.Time, requestID uuid.UUID) error
	RemoveSupportMember(ctx context.Context, tx pgx.Tx, orgID, userID, requestID uuid.UUID) error
}

// Sessions are the live sessions of the gateways (*session.Service). It works in the
// caller's tx, which runs as werbot_system. A call asks a portion of the sessions of an
// ended access to end; more: there can be others.
type Sessions interface {
	TerminateSupportSessions(ctx context.Context, tx pgx.Tx, orgID, requestID uuid.UUID, reason string) (more bool, err error)
}

// EmailQueue queues an email in the caller's tx (*notify.Queue). ref is the request
// that MailFailed gets when the email cannot be sent.
type EmailQueue interface {
	EnqueueRefTx(ctx context.Context, tx pgx.Tx, to, template string, ref uuid.UUID, data map[string]string) error
}

// ChannelEvent is a notification of the approval channels with its texts.
type ChannelEvent struct {
	Kind             string // sdk.NotifySupportAccess
	OrgID            uuid.UUID
	Recipients       []uuid.UUID
	Title, Text, URL string
}

// ChannelQueue queues an event for the approval channels in the caller's tx.
type ChannelQueue interface {
	EnqueueTx(ctx context.Context, tx pgx.Tx, ev ChannelEvent) error
}

// Config is what a Service works with.
type Config struct {
	Pool         *pgxpool.Pool
	Identity     Identity
	Sessions     Sessions
	Emails       EmailQueue
	Channels     ChannelQueue // nil: no channels
	WebURL       string       // base of the links (config.WebURL)
	MailDelivery bool         // emails reach their recipients (SMTP configured); false: no access starts without an approval
}

// Service decides who gets support access and until when.
type Service struct {
	cfg      Config
	deciding *dbx.Places // by organization (about)
}

// New returns a Service.
func New(cfg Config) *Service { return &Service{cfg: cfg, deciding: dbx.DecisionPlaces(cfg.Pool)} }

// Request is a support access request. ExpiresAt is until when an owner can decide,
// once the access has started when it ends or has ended. RequestedBy is nil and
// RequesterEmail "" when the account is deleted. The address is not for the events,
// the emails or the channels. OrgName is set by Create, List and Get. MSPName is the
// name that the parent organization had when an admin of it asked (EnterMSP), "" for
// support of the installation; Standing: it started without an owner's approval.
type Request struct {
	ID, OrgID            uuid.UUID
	RequestedBy          *uuid.UUID
	OrgName              string
	RequesterName        string
	RequesterEmail       string
	Reason, Ticket       string
	Role, Status         string
	Duration             time.Duration
	Emergency            bool
	MSPName              string
	Standing             bool
	MailFailed           bool // an owner did not get the email about it
	DecidedBy            *uuid.UUID
	DecidedAt, StartedAt *time.Time
	ExpiresAt, CreatedAt time.Time
}

func fromRow(r dbq.SupportAccessRequest) Request {
	return Request{ID: r.ID, OrgID: r.OrgID, RequestedBy: r.RequestedBy, RequesterName: r.RequesterName, RequesterEmail: r.RequesterEmail,
		Reason: r.Reason, Ticket: r.Ticket, Role: r.Role, Status: r.Status,
		Duration:  time.Duration(r.Duration.Microseconds) * time.Microsecond, // at most 4 hours, so without days
		Emergency: r.Emergency, MSPName: r.MspName, Standing: r.MspName != "" && r.StartedAt != nil && r.DecidedBy == nil, MailFailed: r.MailFailedAt != nil, DecidedBy: r.DecidedBy, DecidedAt: r.DecidedAt,
		StartedAt: r.StartedAt, ExpiresAt: r.ExpiresAt, CreatedAt: r.CreatedAt}
}
