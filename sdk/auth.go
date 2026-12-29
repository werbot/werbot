package sdk

import (
	"context"
	"errors"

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
	// ErrDomainNotVerified refuses a new person whose email is outside the verified domains
	// of the organization, in a cloud. It is the same whether or not the email has an
	// account; the organization verifies the domain or invites the person.
	ErrDomainNotVerified = errors.New("sdk: the domain is not verified by the organization")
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
// organization in the module's transaction tx, but for CreateUser and
// CreateOrganization, which make a new account and a new organization, and
// MailOwners(ctx, tx, m, lost, linkOnly) (links int, err error) of
// ownermail.go, which gives accounts password links; their errors match the
// sdk errors above with errors.Is, and an error leaves tx for the caller to
// roll back, unless the method says it keeps tx usable.
type Identity interface {
	// ExternalLogin signs in the user id that ref vouched for: the user linked
	// to the subject, else the member with the verified email, else a new
	// member when ref allows signup. Anything else is a permission error, or,
	// for a new member, ErrDomainNotVerified in a cloud, ErrOrgInactive when the
	// organization is not active and ErrLimitReached when its plan has no place left. The mapping of ref
	// syncs the user's teams and role (an owner keeps the role). A form login
	// (ref.Password) of a user with a second factor answers MFAToken instead
	// of Token.
	ExternalLogin(ctx context.Context, ref IdPRef, id ExternalIdentity, userAgent string) (LoginResult, error)
	// ChangingMembers runs fn, which opens a transaction of orgID that calls CloseAccess,
	// Deprovision, Reactivate, RevokeSessions, Provision or KeepsOwnerSignIn. These wait
	// for the locks of others with a connection of the pool, so only a few such transactions
	// run at once, one for each organization, and the next ones wait before they take a
	// connection. After 5 s fn does not run, and the error has the SQLSTATE 55P03 (method SQLState), as a wait for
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
	// ErrLimitReached without a place left in its plan. In a cloud everybody but a member is
	// ErrDomainNotVerified before that, unless orgID verified the domain of the email.
	// Call Host.Grant for orgID before you open tx: a plan
	// that is not cached is asked for while tx holds a connection, and a
	// limit that cannot be read in time does not apply. In one transaction it
	// comes before Deprovision and RevokeSessions, as Reactivate does. tx has the
	// account of an existing user from then on, for which sign-ins to other organizations
	// wait, so it gives up every wait for a lock after half a second: whoever disables
	// a member calls CloseAccess before, in a transaction of its own.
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
	// ApplyRoleMappings is ApplyRoleMapping for each user of groups in a few round trips,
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
	// CreateUser creates the account of a person who proved to the module that the
	// mailbox of email is theirs (ASCII, any case): with name, 1-128 characters, and password,
	// 12-256 characters, a login made from the address, no organization and no right
	// over the installation. Bad input is ErrInvalidArgument and an email in use
	// ErrAlreadyExists; both keep tx usable. It asks nobody else about the address:
	// whether an organization that verified its domain wants the account is for the
	// caller to decide, as is the event. tx is one of Host.System. A second call for the
	// same address or login waits until tx ends.
	CreateUser(ctx context.Context, tx pgx.Tx, email, name, password string) (uuid.UUID, error)
	// AllowLetter counts a letter to address that a stranger asked for, such as the link of a
	// sign-up, and reports whether it may go out: 3 an hour and 6 a day for one mailbox,
	// whose tags and spellings count together, and together with what the core sends in this
	// way. Ask right before the letter, after every other refusal and before you open a
	// transaction. Send nothing on an error or on false, and do not tell the visitor of
	// false: others may have asked for the letters.
	AllowLetter(ctx context.Context, address string) (bool, error)
	// CreateOrganization creates the organization name, 1-128 characters, with the
	// default settings and ownerUserID as its owner, whoever may create organizations in
	// this installation. No owner or a bad name is ErrInvalidArgument, an account that
	// does not exist ErrNotFound, which ends tx. The caller writes the event. tx is one of
	// Host.System.
	CreateOrganization(ctx context.Context, tx pgx.Tx, name string, ownerUserID uuid.UUID) (uuid.UUID, error)
	// KeepsOwnerSignIn is ErrNoOwnerSignIn when an active owner of orgID can sign in to it
	// now and none could without the features lost, as after a smaller plan: the providers
	// of an AuthConnector with such a Feature are gone then. Where nobody can sign in
	// already it is nil. Both keep tx usable; a connector that cannot answer is another error.
	//
	// tx is one of Host.System, opened in ChangingMembers for orgID: the call waits for
	// sign-ins and changes of the owners, and these wait for tx from then on. It is the
	// first lock of tx but for that of Auth.StillInstanceAdmin, which comes before it: tx
	// must not have locked an account, an organization, a membership or a row of the module,
	// or the two can deadlock. A tx asks about one organization.
	//
	// The source of plans is not asked in tx: call LearnOwnerPlans before it.
	KeepsOwnerSignIn(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, lost []Feature) error
	// LearnOwnerPlans asks the source of plans, for at most some seconds, for what
	// KeepsOwnerSignIn has to know: the plan of orgID and those of the other organizations
	// that verified a domain and have an owner of orgID as a member, for the owner may sign in
	// through one of them. A provider under a plan that nobody could tell counts, as it does
	// at a sign-in. Never call it in a transaction or in ChangingMembers.
	LearnOwnerPlans(ctx context.Context, orgID uuid.UUID) error
	ownerMail
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}
