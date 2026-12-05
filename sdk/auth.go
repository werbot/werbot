package sdk

import (
	"context"
	"errors"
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
	// keeps the role).
	ExternalLogin(ctx context.Context, ref IdPRef, id ExternalIdentity, userAgent string) (LoginResult, error)
}
