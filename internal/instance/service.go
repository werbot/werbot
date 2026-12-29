package instance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/instance/dbq"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rpcid"
)

// Service manages the installation. Every method but CreateOwnOrganization is
// for instance admins; their role in an organization does not matter.
type Service struct {
	// Limits gives the plans for the limit of Free organizations; nil: no
	// limit. Set it before the server serves.
	Limits *limits.Service

	pool    *pgxpool.Pool
	orgs    Orgs
	life    Lifecycle
	support Support
	audit   Audit
}

// New returns a Service over pool.
func New(pool *pgxpool.Pool, orgs Orgs, life Lifecycle, support Support, audit Audit) *Service {
	return &Service{pool: pool, orgs: orgs, life: life, support: support, audit: audit}
}

// admin returns the caller, an instance admin.
func admin(ctx context.Context) (principal.Principal, error) {
	if err := principal.RequireInstanceAdmin(ctx); err != nil {
		return principal.Principal{}, err
	}
	return principal.Require(ctx)
}

// system runs fn as werbot_system: the installation belongs to no organization.
func (s *Service) system(ctx context.Context, fn func(tx pgx.Tx, q *dbq.Queries) error) error {
	return dbx.System(ctx, s.pool, dbx.ReasonInstance, func(tx pgx.Tx) error { return fn(tx, dbq.New(tx)) })
}

// ListOrganizations returns a page of the organizations, oldest first, and
// the next page number (0 after the last). Page 0 is 1; a page size of 0 is
// 50, above 200 is 200.
func (s *Service) ListOrganizations(ctx context.Context, page, pageSize int) ([]Organization, int, error) {
	if _, err := admin(ctx); err != nil {
		return nil, 0, err
	}
	return paged(page, pageSize, func(limit, offset int32) (out []Organization, err error) {
		err = s.system(ctx, func(_ pgx.Tx, q *dbq.Queries) (err error) {
			out, err = organizations(ctx, q, dbq.ListOrganizationsParams{RowOffset: offset, RowLimit: limit})
			return err
		})
		return out, err
	})
}

// paged returns a page of the rows that read gets and the next page number, as
// ListOrganizations says.
func paged[T any](page, pageSize int, read func(limit, offset int32) ([]T, error)) ([]T, int, error) {
	if page < 0 || page > maxPage || pageSize < 0 {
		return nil, 0, fmt.Errorf("invalid page: %w", apperr.ErrInvalidArgument)
	}
	page, pageSize = max(page, 1), min(pageSize, maxPageSize)
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	out, err := read(int32(pageSize+1), int32((page-1)*pageSize)) //nolint:gosec // bounded above
	if err != nil {
		return nil, 0, err
	}
	if len(out) > pageSize { // the extra row proves a next page
		return out[:pageSize], page + 1, nil
	}
	return out, 0, nil
}

func organizations(ctx context.Context, q *dbq.Queries, arg dbq.ListOrganizationsParams) ([]Organization, error) {
	arg.Today = pgtype.Date{Time: time.Now().UTC(), Valid: true}
	rows, err := q.ListOrganizations(ctx, arg)
	out := make([]Organization, len(rows))
	for i, r := range rows {
		out[i] = Organization{ID: r.ID, Name: r.Name, State: r.State, CreatedAt: r.CreatedAt, ParentID: r.ParentID, Members: r.Members, Active30d: r.Active30d}
	}
	return out, err
}

// CreateOrganization creates the organization name without members and
// invites ownerEmail as its owner (instance.org.create). The caller does not
// become a member.
func (s *Service) CreateOrganization(ctx context.Context, name, ownerEmail string) (Organization, error) {
	p, err := admin(ctx)
	if err != nil {
		return Organization{}, err
	}
	var out Organization
	err = s.system(ctx, func(tx pgx.Tx, q *dbq.Queries) error {
		id, err := s.orgs.CreateOrganization(ctx, tx, name, uuid.Nil)
		if err == nil {
			err = s.orgs.InviteOwner(clientip.Hide(ctx), tx, id, ownerEmail) // its log shows no address of p
		}
		if err := stillAdmin(ctx, tx, p, err); err != nil {
			return err
		}
		if err := auditOrgCreate(ctx, tx, p, id, name); err != nil {
			return err
		}
		created, err := organizations(ctx, q, dbq.ListOrganizationsParams{ID: &id, RowLimit: 1})
		if err != nil {
			return err
		}
		out = created[0] // inserted above, in this transaction
		return nil
	})
	return out, err
}

// SuspendOrganization suspends the organization orgID (Lifecycle.Suspend).
func (s *Service) SuspendOrganization(ctx context.Context, orgID string) error {
	p, id, err := adminOf(ctx, orgID)
	if err != nil {
		return err
	}
	return s.life.Suspend(ctx, p, id)
}

// ResumeOrganization makes the organization orgID active (Lifecycle.Resume).
func (s *Service) ResumeOrganization(ctx context.Context, orgID string) error {
	p, id, err := adminOf(ctx, orgID)
	if err != nil {
		return err
	}
	return s.life.Resume(ctx, p, id)
}

// DeleteOrganization marks the organization orgID for deletion
// (Lifecycle.DeleteByAdmin).
func (s *Service) DeleteOrganization(ctx context.Context, orgID string) (time.Time, error) {
	p, id, err := adminOf(ctx, orgID)
	if err != nil {
		return time.Time{}, err
	}
	return s.life.DeleteByAdmin(ctx, p, id)
}

// adminOf is admin with the organization of the request.
func adminOf(ctx context.Context, orgID string) (principal.Principal, uuid.UUID, error) {
	p, err := admin(ctx)
	if err != nil {
		return p, uuid.Nil, err
	}
	id, err := rpcid.One(orgID)
	return p, id, err
}

// Settings returns the settings of the installation.
func (s *Service) Settings(ctx context.Context) (Settings, error) {
	if _, err := admin(ctx); err != nil {
		return Settings{}, err
	}
	return s.settings(ctx)
}

func (s *Service) settings(ctx context.Context) (out Settings, err error) {
	err = s.system(ctx, func(_ pgx.Tx, q *dbq.Queries) (err error) {
		out.OrgCreation, err = q.GetOrgCreation(ctx)
		return err
	})
	return out, err
}

// UpdateSettings writes the fields of in named by paths (proto field names)
// and returns the stored settings (instance.settings.update).
func (s *Service) UpdateSettings(ctx context.Context, in Settings, paths []string) (Settings, error) {
	p, err := admin(ctx)
	if err != nil {
		return Settings{}, err
	}
	if err := checkUpdate(in, paths); err != nil {
		return Settings{}, err
	}
	var out Settings
	err = s.system(ctx, func(tx pgx.Tx, q *dbq.Queries) (err error) {
		out.OrgCreation, err = q.SetOrgCreation(ctx, in.OrgCreation)
		if err := stillAdmin(ctx, tx, p, err); err != nil {
			return err
		}
		return audit(ctx, tx, p, auditlog.Event{Action: "instance.settings.update", TargetType: "installation",
			Data: map[string]any{"org_creation": out.OrgCreation}})
	})
	return out, err
}

// checkUpdate refuses an update without fields, of an unknown field or to an
// unknown value.
func checkUpdate(in Settings, paths []string) error {
	if len(paths) == 0 {
		return fmt.Errorf("update_mask is empty: %w", apperr.ErrInvalidArgument)
	}
	for _, path := range paths {
		if path != "org_creation" {
			return fmt.Errorf("unknown settings field %q: %w", path, apperr.ErrInvalidArgument)
		}
	}
	if in.OrgCreation != OrgCreationAdmins && in.OrgCreation != OrgCreationUsers {
		return fmt.Errorf("org_creation must be %s or %s: %w", OrgCreationAdmins, OrgCreationUsers, apperr.ErrInvalidArgument)
	}
	return nil
}

// errNotDeleted: others hold the locks of the account.
var errNotDeleted = fmt.Errorf("the account has not been deleted, try again later: %w", apperr.ErrUnavailable)

// DeleteUser deletes the account with email in every organization
// (instance.user.delete). An unknown email is apperr.ErrNotFound; the sole
// owner of an organization and the last instance admin are
// apperr.ErrFailedPrecondition. When the database gave up a wait, the account
// is still there (errNotDeleted).
func (s *Service) DeleteUser(ctx context.Context, email string) error {
	p, err := admin(ctx)
	if err != nil {
		return err
	}
	if err := s.orgs.LearnAccountPlans(ctx, email); err != nil {
		return err
	}
	err = s.orgs.ChangingMembers(ctx, p.UserID, func(ctx context.Context) error {
		return s.system(ctx, func(tx pgx.Tx, q *dbq.Queries) error {
			own, err := lockOwn(ctx, tx, q, p, email)
			if err != nil {
				return err
			}
			id, err := s.orgs.DeleteUser(ctx, tx, email)
			if !own {
				err = stillAdmin(ctx, tx, p, err)
			}
			if err != nil {
				return err
			}
			return audit(ctx, tx, p, auditlog.Event{Action: "instance.user.delete", TargetType: "user", TargetID: id.String(),
				Data: map[string]any{"email": strings.ToLower(email)}})
		})
	})
	if ctx.Err() == nil && apperr.IsBusy(err) {
		slog.WarnContext(ctx, "database busy: the deletion of an account by an instance admin is given up", "err", err)
		return errNotDeleted
	}
	return err
}

// lockOwn reports whether email is that of p, whose account is gone after the deletion:
// then p must be an instance admin before it, and stays one until tx ends.
func lockOwn(ctx context.Context, tx pgx.Tx, q *dbq.Queries, p principal.Principal, email string) (bool, error) {
	own, err := q.HasEmail(ctx, dbq.HasEmailParams{ID: p.UserID, Email: email})
	if err != nil || !own {
		return false, err
	}
	if err := orgstate.LockInstallation(ctx, tx); err != nil {
		return false, err
	}
	return true, orgstate.RequireAdmin(ctx, tx, p.UserID)
}

// stillAdmin is err, the end of what p changed in tx, or the refusal when p is no instance
// admin any more: the change can have waited since admin.
func stillAdmin(ctx context.Context, tx pgx.Tx, p principal.Principal, err error) error {
	if lost := orgstate.RequireAdmin(ctx, tx, p.UserID); err == nil || errors.Is(lost, apperr.ErrPermissionDenied) {
		return lost
	}
	return err
}

// auditOrgCreate records instance.org.create for the organization id.
func auditOrgCreate(ctx context.Context, tx pgx.Tx, p principal.Principal, id uuid.UUID, name string) error {
	return audit(ctx, tx, p, auditlog.Event{Action: "instance.org.create", TargetType: "organization", TargetID: id.String(),
		Data: map[string]any{"org_id": id.String(), "name": name}})
}

// audit writes e by p; without e.OrgID it is an event of the installation.
func audit(ctx context.Context, tx pgx.Tx, p principal.Principal, e auditlog.Event) error {
	e.ActorUserID, e.ActorKind, e.IP = &p.UserID, "user", clientip.From(ctx)
	return auditlog.Write(ctx, tx, e)
}
