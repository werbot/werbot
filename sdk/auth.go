package sdk

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Errors a module returns from external login calls; the core compares them
// with errors.Is.
var (
	// ErrNotSupported answers a call a module does not implement.
	ErrNotSupported = errors.New("sdk: not supported")
	// ErrInvalidCredentials answers a login, password or assertion the
	// identity provider refused.
	ErrInvalidCredentials = errors.New("sdk: invalid credentials")
	// ErrNotFound answers an object that does not exist.
	ErrNotFound = errors.New("sdk: not found")
)

// Principal is the authenticated caller of a request. AgentID is set for an
// agent run token; MFAAt is when the session last passed a second factor.
type Principal struct {
	UserID, OrgID uuid.UUID
	Role          string
	AgentID       *uuid.UUID
	MFAAt         *time.Time
}

// Auth checks the caller of a request. Its errors are Connect errors a
// handler returns as they are.
type Auth interface {
	// Principal returns the caller; none is CodeUnauthenticated.
	Principal(ctx context.Context) (Principal, error)
	// RequireRole is Principal plus a role check: CodePermissionDenied when
	// the caller's role is not in roles.
	RequireRole(ctx context.Context, roles ...string) (Principal, error)
	// RequireFreshMFA applies the core rule of procedures that need a recent
	// second factor: CodePermissionDenied "mfa required" when it fails.
	RequireFreshMFA(ctx context.Context) error
}

// ClaimMapping matches the claim Claim of a user against Regex (anchored at
// both ends) and gives the team TeamID or the role Role ("admin" or
// "member"). The JSON form is the one stored in claims_mapping columns.
type ClaimMapping struct {
	Claim  string     `json:"claim"`
	Regex  string     `json:"regex"`
	TeamID *uuid.UUID `json:"team_id,omitempty"`
	Role   string     `json:"role,omitempty"`
}

// ExternalIdentity is a user an identity provider vouched for. Claims holds
// every attribute the mapping may match; the key "groups" is taken from Groups.
type ExternalIdentity struct {
	Subject, Email string
	EmailVerified  bool
	Name           string
	Groups         []string
	Claims         map[string][]string
}

// IdPRef is the identity provider of an external login. Lookup finds the
// user linked to subject; Link records the link of userID to subject in the
// login transaction tx on every successful login. Kind is "oidc", "saml",
// "ldap" or a connector kind; Password marks a form login (login and
// password), set by the core.
type IdPRef struct { //nolint:revive // name fixed by contract
	OrgID, IdPID uuid.UUID //nolint:revive // name fixed by contract
	Kind         string
	AllowSignup  bool
	Mapping      []ClaimMapping
	Password     bool
	Lookup       func(ctx context.Context, subject string) (userID uuid.UUID, ok bool, err error)
	Link         func(ctx context.Context, tx pgx.Tx, userID uuid.UUID, subject string) error
}

// LoginResult answers a login: Token is the new session, or, for a user with
// a second factor, MFAToken with the Methods to finish the login with (a
// subset of "webauthn", "totp", "recovery" in that order) and, with
// "webauthn", the assertion options as JSON.
type LoginResult struct {
	Token, MFAToken string
	Methods         []string
	WebAuthnOptions []byte
}

// Identity is the core identity service a module signs users in with.
type Identity interface {
	// ExternalLogin signs in the user id that ref vouched for: the user
	// linked to the subject, else the member with the verified email, else
	// a new member when ref allows signup. Anything else is a permission
	// error. The mapping of ref syncs the user's teams and role (an owner
	// keeps the role). A form login (ref.Password) of a user with a second
	// factor answers MFAToken instead of Token.
	ExternalLogin(ctx context.Context, ref IdPRef, id ExternalIdentity, userAgent string) (LoginResult, error)
}

// IdPInfo is an enabled identity provider of a connector on the login page;
// Password marks a provider that signs in with a login and password form.
type IdPInfo struct { //nolint:revive // name fixed by contract
	ID       uuid.UUID
	Name     string
	Kind     string
	Password bool
}

// RecheckResult is the current state of a linked user at the identity
// provider: an inactive user loses its sessions; Groups feed the mapping.
type RecheckResult struct {
	Active bool
	Groups []string
}

// ExternalLink is a user linked to subject of the identity provider of Ref.
type ExternalLink struct {
	Ref     IdPRef
	UserID  uuid.UUID
	Subject string
}

// AuthConnector is an external login kind a module adds with
// Host.AddAuthConnector. The core answers for it only while Feature is
// granted: without the grant List and StaleLinks return nothing, Begin,
// Finish and Password a permission error and Recheck ErrNotSupported,
// and the connector is not called.
type AuthConnector interface {
	// Kind is the connector's name in URLs: ^[a-z][a-z0-9_]{0,31}$, not
	// "oidc" or "password".
	Kind() string
	// Feature is the license feature of the connector, one of its module's.
	Feature() Feature
	// List returns the enabled identity providers of orgID.
	List(ctx context.Context, orgID uuid.UUID) ([]IdPInfo, error)
	// Begin redirects the browser to the identity provider idpID, or
	// returns ErrNotSupported.
	Begin(ctx context.Context, idpID uuid.UUID, w http.ResponseWriter, r *http.Request) error
	// Finish checks the identity provider's answer r and returns the user
	// it vouched for.
	Finish(ctx context.Context, r *http.Request) (IdPRef, ExternalIdentity, error)
	// Password checks login and password at the identity provider idpID,
	// or returns ErrNotSupported.
	Password(ctx context.Context, idpID uuid.UUID, login, password string) (IdPRef, ExternalIdentity, error)
	// Recheck returns the current state of subject at idpID.
	Recheck(ctx context.Context, idpID uuid.UUID, subject string) (RecheckResult, error)
	// StaleLinks claims at most limit links checked longer than olderThan
	// ago, oldest first: it marks them checked now (FOR UPDATE SKIP LOCKED),
	// so a failing Recheck does not hand them out again before olderThan.
	StaleLinks(ctx context.Context, olderThan time.Duration, limit int) ([]ExternalLink, error)
}
