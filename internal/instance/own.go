package instance

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/instance/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rate"
)

// errBoundSession refuses a session bound to its organization
// (Principal.IdPBound). The text is that of a refused switch of organization
// (identity); domains do not import each other.
var errBoundSession = fmt.Errorf("sign in again to open another organization: %w", apperr.ErrFailedPrecondition)

// CreateOwnOrganization creates the organization name with the caller as its
// owner and returns its id (organization.create in it, instance.org.create).
// Others than instance admins need org_creation = OrgCreationUsers and create
// at most OrgCreateLimit organizations in an OrgCreateWindow; in a cloud they
// also own at most FreeOrgsPerOwner Free ones. A session that acts only in its
// organization creates none, whoever the user is.
func (s *Service) CreateOwnOrganization(ctx context.Context, name string) (uuid.UUID, error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	if p.IdPBound {
		return uuid.Nil, errBoundSession
	}
	asAdmin := principal.RequireInstanceAdmin(ctx) == nil
	check, err := s.admit(ctx, p.UserID, asAdmin)
	if err != nil {
		return uuid.Nil, err
	}
	var id uuid.UUID
	err = s.system(ctx, func(tx pgx.Tx, _ *dbq.Queries) (err error) {
		if err := check(tx); err != nil {
			return err
		}
		id, err = s.orgs.CreateOrganization(ctx, tx, name, p.UserID)
		if asAdmin {
			err = stillAdmin(ctx, tx, p, err)
		}
		if err != nil {
			return err
		}
		if err := audit(ctx, tx, p, auditlog.Event{OrgID: &id, Action: "organization.create", TargetType: "organization",
			TargetID: id.String(), Data: map[string]any{"name": name}}); err != nil {
			return err
		}
		return AuditOrgCreate(ctx, tx, p, id, name, nil)
	})
	if err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

// admit returns what the transaction of a creation by user checks first.
// Instance admins pass; others pass admitUser now and freeLimit then.
func (s *Service) admit(ctx context.Context, user uuid.UUID, asAdmin bool) (func(pgx.Tx) error, error) {
	if asAdmin {
		return unchecked, nil
	}
	if err := s.admitUser(ctx, user); err != nil {
		return nil, err
	}
	return s.freeLimit(ctx, user)
}

// admitUser applies org_creation, then counts one creation of user
// (rate.Allow commits on its own); a store error refuses too.
func (s *Service) admitUser(ctx context.Context, user uuid.UUID) error {
	set, err := s.settings(ctx)
	if err != nil {
		return err
	}
	if set.OrgCreation != OrgCreationUsers {
		return fmt.Errorf("organization creation is restricted to instance admins: %w", apperr.ErrPermissionDenied)
	}
	ok, err := rate.Allow(ctx, s.pool, "org_create:"+user.String(), OrgCreateLimit, OrgCreateWindow)
	if err == nil && !ok {
		err = fmt.Errorf("too many organizations created, try again later: %w", apperr.ErrResourceExhausted)
	}
	return err
}

// AuditOrgCreate records instance.org.create by p for the organization id, a child of
// parent (nil: it has none).
func AuditOrgCreate(ctx context.Context, tx pgx.Tx, p principal.Principal, id uuid.UUID, name string, parent *uuid.UUID) error {
	data := map[string]any{"org_id": id.String(), "name": name}
	if parent != nil {
		data["parent_id"] = parent.String()
	}
	return audit(ctx, tx, p, auditlog.Event{Action: "instance.org.create", TargetType: "organization", TargetID: id.String(), Data: data})
}
