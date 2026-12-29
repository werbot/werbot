// Package identity owns users, memberships and cookie sessions: setup, login,
// logout and the middleware that turns a session cookie into a principal.
package identity

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// Config holds identity settings from the server configuration.
type Config struct {
	WebURL        string             // base of links in emails (config.WebURL)
	MailDelivery  bool               // emails reach their recipients (SMTP configured); false: a new email is refused
	SecureCookies bool               // false only for WERBOT_ENV=development
	Logger        *slog.Logger       // nil: slog.Default()
	Box           *secretbox.Box     // seals what belongs to an account or the installation: TOTP secrets, the AS key
	Keys          *orgkey.Keys       // seals the secrets of an organization with its key: its CAs, its LLM key
	Metrics       *metrics.Registry  // nil: a private registry
	Connectors    *Connectors        // external login kinds of the modules; nil: none
	KeyStores     *keystore.Registry // CA keys in key stores; nil: only built-in keys sign
	PlanLimits    *limits.Service    // the limits of the organizations' plans; nil: none
}

// EmailQueue enqueues an email in the caller's transaction. RehearseTx does the same work
// and queues nothing.
type EmailQueue interface {
	EnqueueTx(ctx context.Context, tx pgx.Tx, to, template string, data map[string]string) error
	RehearseTx(ctx context.Context, tx pgx.Tx, to, template string, data map[string]string) error
}

// User is a person who can sign in.
type User struct {
	ID                 uuid.UUID
	Email, Login, Name string
	CreatedAt          time.Time
	PendingEmail       string // a new email waiting for its link (readProfile only); "" for none
}

// SessionInfo describes the current session's user, organization and role.
type SessionInfo struct {
	User    User
	OrgID   uuid.UUID
	OrgName string
	Role    string
	// OrgState is orgstate.Active, Suspended or PendingDeletion; PurgeAfter is set
	// with the last one only.
	OrgState   string
	PurgeAfter *time.Time
	ParentID   *uuid.UUID // of the organization; nil at the top level
	Support    []SupportBanner
}

// SupportBanner is a support access to the organization that goes on: User is the
// name of the person with the login, never the address.
type SupportBanner struct {
	RequestID uuid.UUID
	ExpiresAt time.Time
	User      string
	Emergency bool
	MSPName   string // the parent organization that the person comes from; "": support
}

// SetupInput is the first owner and organization created by Setup.
type SetupInput struct {
	Email, Login, Name, Password, OrganizationName string
}

// UserRef identifies an organization member for other domains. TeamIDs are
// the member's teams in the organization, sorted; nil when there are none.
type UserRef struct {
	UserID  uuid.UUID
	Login   string
	Role    string
	TeamIDs []uuid.UUID
}

// errInvalidCredentials is the single answer for an unknown email, a wrong
// password and a user without membership.
var errInvalidCredentials = fmt.Errorf("invalid credentials: %w", apperr.ErrUnauthenticated)
