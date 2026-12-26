package sdk

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Errors a module returns from external login calls and Identity returns to
// a module; both sides compare them with errors.Is.
var (
	// ErrNotSupported answers a call a module does not implement.
	ErrNotSupported = errors.New("sdk: not supported")
	// ErrInvalidCredentials answers a login, password or assertion the
	// identity provider refused.
	ErrInvalidCredentials = errors.New("sdk: invalid credentials")
	// ErrNotFound answers an object that does not exist.
	ErrNotFound = errors.New("sdk: not found")
	// ErrAlreadyExists answers a name or object that is already taken.
	ErrAlreadyExists = errors.New("sdk: already exists")
	// ErrInvalidArgument answers input the core refuses.
	ErrInvalidArgument = errors.New("sdk: invalid argument")
	// ErrLastOwner refuses to disable the last enabled owner of an
	// organization.
	ErrLastOwner = errors.New("sdk: last owner cannot be disabled")
	// ErrNoOwnerSignIn refuses to take away the last way in which an active
	// owner of an organization signs in to it.
	ErrNoOwnerSignIn = errors.New("sdk: no owner could sign in")
	// ErrOrgInactive refuses to give access in an organization that is
	// suspended, waits for its deletion or is being purged. Taking access away
	// still works there, and so does a call that changes nothing.
	ErrOrgInactive = errors.New("sdk: organization is not active")
	// ErrRemoving refuses to enable or provision a member whom an owner or admin is
	// removing from the organization: the access is closed, the rest of the removal is not
	// done. After the removal the user is no member and may be provisioned again.
	ErrRemoving = errors.New("sdk: the member is being removed")
)

// The reasons Identity.Deprovision and Identity.RevokeSessions accept.
const (
	ReasonSCIM = "scim"
	ReasonSSF  = "ssf"
	ReasonIdP  = "idp" //nolint:revive // name fixed by contract
	// ReasonInactive: no activity for 90 days (compliance reports).
	ReasonInactive = "inactive"
)

// ProvisionInput is a user an identity provider provisions: Email is
// required, Name defaults to Email, LoginHint (an email or a login) gives
// the login, else Email does.
type ProvisionInput struct {
	Email, Name, LoginHint string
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
// login transaction tx on every successful login; while the database is busy the login
// tries again in a new one, so Link keeps nothing of a call beside tx. Kind is "oidc", "saml",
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

// Identity is the core identity service a module signs users in and
// provisions them with. The methods that take tx change only rows of the
// organization in the module's transaction tx; their errors match the sdk
// errors above with errors.Is, and an error leaves tx for the caller to
// roll back, unless the method says it keeps tx usable.
type Identity interface {
	// ExternalLogin signs in the user id that ref vouched for: the user linked
	// to the subject, else the member with the verified email, else a new
	// member when ref allows signup. Anything else is a permission error, or,
	// for a new member, ErrOrgInactive when the organization is not active and
	// ErrLimitReached when its plan has no place left. The mapping of ref
	// syncs the user's teams and role (an owner keeps the role). A form login
	// (ref.Password) of a user with a second factor answers MFAToken instead
	// of Token.
	ExternalLogin(ctx context.Context, ref IdPRef, id ExternalIdentity, userAgent string) (LoginResult, error)
	// ChangingMembers runs fn, which opens a transaction of orgID that calls CloseAccess,
	// Deprovision, Reactivate, RevokeSessions or Provision. These wait for the locks of
	// others with a connection of the pool, so only a few such transactions run at once, one
	// for each organization, and the next ones wait before they take a connection. After 5 s
	// fn does not run, and the error has the SQLSTATE 55P03 (method SQLState), as a wait for
	// a lock that the database gave up: nothing has changed, try again later. Open the
	// transaction with the ctx that fn gets: it gives up a wait for a lock after 4 s, with
	// the same SQLSTATE. Never call it in a transaction or in another ChangingMembers.
	ChangingMembers(ctx context.Context, orgID uuid.UUID, fn func(ctx context.Context) error) error
	// ChangingGroups is ChangingMembers for a transaction that calls QueueRoles for the
	// people of a group of a directory: with thousands of them it goes on for many seconds,
	// so it has places of its own, also one for each organization, and ChangingMembers does
	// not wait for it. The transaction must not call what ChangingMembers names.
	ChangingGroups(ctx context.Context, orgID uuid.UUID, fn func(ctx context.Context) error) error
	// CloseAccess is the short first part of Deprovision, with the same arguments, refusals
	// and event: it disables the membership, so the user is out as soon as tx commits. Call
	// it in a transaction of its own before the one with Deprovision, which then ends the
	// rest: when that one has to be tried again, the user is out already. As for
	// Deprovision, tx must not have locked a membership of orgID before.
	CloseAccess(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason, source string) error
	// Deprovision disables the membership of userID in orgID for reason
	// (ReasonSCIM, ReasonSSF, ReasonIdP or ReasonInactive; source, 1-128 bytes, names the
	// caller): it ends the user's sessions there, revokes grants and
	// approvals and ends the user's agent runs. Another reason or source is
	// ErrInvalidArgument, a user outside orgID ErrNotFound. For a member who is
	// disabled already it ends what is left and writes no second event; the last enabled
	// owner is ErrLastOwner. These refusals keep tx usable. It waits for the session
	// starts of the owners and of the user before it locks their memberships: tx must not
	// have locked a membership of orgID itself before, or the two can deadlock.
	Deprovision(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason, source string) error
	// Reactivate enables a disabled membership; role and teams stay, no
	// session is restored, and what is left of an earlier access ends first.
	// An enabled member is left as is. A source outside
	// 1-128 bytes is ErrInvalidArgument, a user outside orgID ErrNotFound. It
	// is ErrRemoving while the member is being removed, ErrOrgInactive when orgID
	// is not active, and ErrLimitReached without
	// a place left in its plan; all three keep tx usable. Call Host.Grant for orgID
	// before you open tx, as for Provision. Call it before Deprovision and
	// RevokeSessions, or in a transaction of its own: after them it can
	// deadlock with another change of the members. As for Deprovision, tx must
	// not have locked a membership of orgID before.
	Reactivate(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, source string) error
	// RevokeSessions ends the user's sessions in orgID for reason, as
	// Deprovision does, and keeps the membership. Another reason is
	// ErrInvalidArgument, a user outside orgID ErrNotFound. As for Deprovision,
	// tx must not have locked a membership of orgID before.
	// A transaction that calls this, Deprovision or CloseAccess about several people goes
	// by the id of the user, as QueueRoles does.
	RevokeSessions(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason string) error
	// Provision returns the user with in.Email and makes it a member of
	// orgID; an existing membership keeps its role and stays disabled when
	// it is (Reactivate enables it), and is ErrRemoving while it is being
	// removed. Unless orgID verified the domain of the
	// email, a user who belongs only to other organizations, an instance admin
	// outside orgID, and a user without an organization or a new one whose
	// email domain another organization verified are ErrAlreadyExists. A user
	// outside orgID with a password who never proved the address (by an
	// invitation, a password reset or a trusted identity provider) is
	// ErrAlreadyExists even with the verified domain. created reports a new
	// user, which has no password: it signs in only through an identity provider.
	// An email without a local part and a domain is ErrInvalidArgument. It
	// looks up users of the whole installation: call it with the tx of
	// Host.System("module:<Name>:provision").
	// A new member is ErrOrgInactive when orgID is not active, and
	// ErrLimitReached without a place left in its plan.
	// Call Host.Grant for orgID before you open tx: a plan
	// that is not cached is asked for while tx holds a connection, and a
	// limit that cannot be read in time does not apply. In one transaction it
	// comes before Deprovision and RevokeSessions, as Reactivate does.
	Provision(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, in ProvisionInput) (userID uuid.UUID, created bool, err error)
	// WithdrawProvider runs fn, which disables or deletes the identity provider idpID of
	// orgID, in a transaction like Host.InOrg, unless no active owner could sign in after it
	// (ErrNoOwnerSignIn; ProviderLister). It waits and fails as ChangingMembers does.
	WithdrawProvider(ctx context.Context, orgID, idpID uuid.UUID, fn func(tx pgx.Tx) error) error
	// QueueRoles makes tx wait for the session starts of those whose role
	// ApplyRoleMapping may change, and later starts and changes of them wait for tx.
	// groups has everybody whose groups tx is about to change, with the names of all
	// groups they are in before or after it. It returns by id who is an admin
	// now or becomes one by any of these groups; the role of nobody else has to
	// be worked out. Call it once in tx, before CreateTeam, RenameTeam, DeleteTeam,
	// SetTeamMember and SetTeamMembers, read the groups of the returned users again after
	// your change, in new statements, and then set the role of each of them once, with
	// ApplyRoleMapping or ApplyRoleMappings. A wait of
	// more than 4 s in all is an error with the SQLSTATE 57014 (method SQLState):
	// nothing has changed, try again later.
	QueueRoles(ctx context.Context, tx pgx.Tx, ref IdPRef, groups map[uuid.UUID][]string) ([]uuid.UUID, error)
	// ApplyRoleMapping sets the role of userID in ref.OrgID from the role
	// rules of ref.Mapping over groups: the highest match, "member" when no
	// rule matches, unchanged without role rules. Team rules are ignored;
	// an owner is never changed and never granted; a user outside
	// ref.OrgID is left alone (nil). Making somebody an admin of an
	// organization that is not active is ErrOrgInactive and keeps tx usable.
	// Call QueueRoles before it. A second change of the role of one person in tx
	// locks the account after the membership, against the order of its deletion.
	ApplyRoleMapping(ctx context.Context, tx pgx.Tx, ref IdPRef, userID uuid.UUID, groups []string) error
	// ApplyRoleMappings is ApplyRoleMapping for each user of groups in a few statements,
	// however many they are. ErrOrgInactive: nobody has become an admin; who is one no
	// more by the rules has lost the role, and tx stays usable.
	ApplyRoleMappings(ctx context.Context, tx pgx.Tx, ref IdPRef, groups map[uuid.UUID][]string) error
	// CreateTeam creates an empty team: a name of 1-64 characters
	// (ErrInvalidArgument), unique in orgID (ErrAlreadyExists, which ends
	// tx: the caller rolls back).
	CreateTeam(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, name string) (uuid.UUID, error)
	// RenameTeam renames the team teamID of orgID; a team outside orgID is
	// ErrNotFound. A name already used ends tx, as in CreateTeam.
	RenameTeam(ctx context.Context, tx pgx.Tx, orgID, teamID uuid.UUID, name string) error
	// DeleteTeam deletes the team teamID of orgID with its memberships; a
	// team outside orgID is ErrNotFound.
	DeleteTeam(ctx context.Context, tx pgx.Tx, orgID, teamID uuid.UUID) error
	// SetTeamMember adds userID to the team teamID (member) or removes it;
	// it keeps tx usable when nothing changes. A team or user outside orgID
	// is ErrNotFound. Adding to a team of an organization that is not active
	// is ErrOrgInactive and keeps tx usable.
	SetTeamMember(ctx context.Context, tx pgx.Tx, orgID, teamID, userID uuid.UUID, member bool) error
	// SetTeamMembers is SetTeamMember for each of userIDs in a few statements, however many
	// they are. To add a user outside orgID is ErrNotFound and nobody joins; to remove one
	// changes nothing.
	SetTeamMembers(ctx context.Context, tx pgx.Tx, orgID, teamID uuid.UUID, userIDs []uuid.UUID, member bool) error
	// UserByVerifiedEmail returns the enabled member of orgID whose email is
	// email (any case) and verified: proven by an accepted invite, a
	// password reset, the link of an email change, or an identity provider
	// of the organization that verified the domain of the address, or of the
	// only organization, that vouched for it. ok is false when no member
	// matches. It reads in tx, the caller's transaction.
	UserByVerifiedEmail(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, email string) (userID uuid.UUID, ok bool, err error)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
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
// Host.AddAuthConnector. The core answers for it only while the license has
// Feature: without it List and StaleLinks return nothing, Begin, Finish and
// Password a permission error and Recheck ErrNotSupported, and the connector
// is not called. For an organization whose plan lacks Feature, List is not
// called, StaleLinks loses its links, and Finish (a permission error) and
// Password (ErrInvalidCredentials, as for a wrong password) are refused after
// the connector answered: only its IdPRef.OrgID names the organization.
// Begin and Recheck name none and follow the license alone.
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
	// or returns ErrNotSupported. An unknown or disabled idpID is
	// ErrNotFound: the core then asks the next connector.
	Password(ctx context.Context, idpID uuid.UUID, login, password string) (IdPRef, ExternalIdentity, error)
	// Recheck returns the current state of subject at idpID.
	Recheck(ctx context.Context, idpID uuid.UUID, subject string) (RecheckResult, error)
	// StaleLinks claims at most limit links checked longer than olderThan
	// ago, oldest first: it marks them checked now (FOR UPDATE SKIP LOCKED),
	// so a failing Recheck does not hand them out again before olderThan.
	StaleLinks(ctx context.Context, olderThan time.Duration, limit int) ([]ExternalLink, error)
}

// LinkReleaser is an optional part of an AuthConnector with StaleLinks: the
// core type-asserts it. ReleaseLink makes the claimed link of subject at idpID
// due again, so the next StaleLinks returns it. The core calls it when the
// database was too busy to apply the answer of Recheck; without it a user whom
// the identity provider reports inactive stays enabled for olderThan longer.
type LinkReleaser interface {
	ReleaseLink(ctx context.Context, idpID uuid.UUID, subject string) error
}
