// Package instance is the installation above its organizations: instance
// admins list, create, suspend and delete organizations, change its settings,
// read its audit events, delete accounts and take the right of an instance admin
// away (InstanceService), and users create organizations of their own when the settings let them.
package instance

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/principal"
)

// Who may create an organization (Settings.OrgCreation).
const (
	OrgCreationAdmins = "admins" // instance admins
	OrgCreationUsers  = "users"  // every signed-in user
)

// OrgCreateLimit is how many organizations a user who is no instance admin
// may create in one OrgCreateWindow.
const (
	OrgCreateLimit  = 5
	OrgCreateWindow = time.Hour
)

// Pages of ListOrganizations and ListAdmins.
const (
	defaultPageSize = 50
	maxPageSize     = 200
	maxPage         = 10_000_000 // as the proto rule; maxPage*maxPageSize fits int32
)

// Orgs is identity's side of the organizations: each function works in the
// caller's werbot_system transaction and leaves the check of the caller and
// the installation audit to this package.
type Orgs interface {
	CreateOrganization(ctx context.Context, tx pgx.Tx, name string, ownerUserID uuid.UUID) (uuid.UUID, error)
	InviteOwner(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, email string) error
	// InviteOwnerAsOperator is InviteOwner that does not tell the organization who asked.
	InviteOwnerAsOperator(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, email string) error
	// LearnAccountPlans comes before the transaction of DeleteUser, which may need the plans
	// of the organizations of the account and does not wait for their source.
	LearnAccountPlans(ctx context.Context, email string) error
	DeleteUser(ctx context.Context, tx pgx.Tx, email string) (uuid.UUID, error)
	// ChangingMembers runs fn, the transaction of DeleteUser, in one of the few places for
	// such changes; who is the caller.
	ChangingMembers(ctx context.Context, who uuid.UUID, fn func(ctx context.Context) error) error
	// RemoveInstanceAdmin reads the right of by again, under its locks.
	RemoveInstanceAdmin(ctx context.Context, tx pgx.Tx, by, userID uuid.UUID) (email string, err error)
}

// Support is what waits for support access: AdminRemoved ends the requests of userID, who
// is no instance admin any more, in the caller's werbot_system transaction.
type Support interface {
	AdminRemoved(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error
}

// Lifecycle changes the state of an organization for the instance admin admin.
// Whether the caller is one is the check of this package; both audits are its own.
type Lifecycle interface {
	Suspend(ctx context.Context, admin principal.Principal, orgID uuid.UUID) error
	Block(ctx context.Context, admin principal.Principal, orgID uuid.UUID) error
	Resume(ctx context.Context, admin principal.Principal, orgID uuid.UUID) error
	// DeleteByAdmin returns when the data of the organization goes at the earliest.
	DeleteByAdmin(ctx context.Context, admin principal.Principal, orgID uuid.UUID) (time.Time, error)
}

// Audit reads the events of the installation: those without an organization.
type Audit interface {
	ListInstanceEvents(ctx context.Context, p principal.Principal, action string, from, to *time.Time, page, pageSize int) ([]*werbotv1.AuditEvent, int, error)
}

// Organization is what an instance admin sees of an organization: metadata,
// never its data. Active30d are the people active in it on the last 30
// UTC days (usage_daily).
type Organization struct {
	ID                 uuid.UUID
	Name, State        string
	CreatedAt          time.Time
	ParentID           *uuid.UUID // nil: no child of another organization
	Members, Active30d int64
}

// Admin is an instance admin. CanManage: this person could manage the installation
// alone (orgstate.Managers).
type Admin struct {
	ID                 uuid.UUID
	Name, Login, Email string
	CanManage          bool
}

// Settings are the settings of the installation.
type Settings struct {
	OrgCreation string // OrgCreationAdmins | OrgCreationUsers
}
