package modules

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/instance"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rate"
	"github.com/werbot/werbot/sdk"
)

const (
	// childCreateLimit is how many children one parent makes within childCreateWindow:
	// each one is a letter to an address of the caller's choice.
	childCreateLimit  = 20
	childCreateWindow = time.Hour
	// orgsWait is how long a change of a child takes from its first statement to its last
	// one: it holds the account of the caller and the parent for no longer.
	orgsWait = 5 * time.Second
)

// parentSettable are the limits that a parent sets for a child. The retention and the
// timeout of statements are the child's own; own_storage would move its new recordings
// out of its bucket, and nothing checks api_rate yet.
var parentSettable = map[sdk.Limit]bool{sdk.LimitActiveHumans: true, sdk.LimitActiveAgents: true,
	sdk.LimitGatewayPools: true, sdk.LimitRelayConnections: true}

var (
	errNotParentAdmin  = fmt.Errorf("not a parent organization admin: %w", apperr.ErrPermissionDenied)
	errNoGrandchildren = fmt.Errorf("child organization cannot have children: %w", apperr.ErrFailedPrecondition)
	errManyChildren    = fmt.Errorf("too many organizations created, try again later: %w", apperr.ErrResourceExhausted)
)

func (m *module) Orgs() sdk.Orgs { return hostOrgs{cfg: &m.host.cfg} }

// hostOrgs is sdk.Orgs: the parent is the organization of the principal, the check of a
// child and its change are one transaction (change).
type hostOrgs struct {
	sdk.Implemented
	cfg *Config
}

var _ sdk.Orgs = hostOrgs{}

func (o hostOrgs) Create(ctx context.Context, parentID uuid.UUID, name, ownerEmail string) (child uuid.UUID, err error) {
	p, err := adminOfParent(ctx, parentID)
	if err != nil {
		return uuid.Nil, apperr.ToConnect(err)
	}
	ownerEmail = strings.ToLower(strings.TrimSpace(ownerEmail)) // as identity stores it
	if err := o.countChild(ctx, p, name, ownerEmail); err != nil {
		return uuid.Nil, apperr.ToConnect(err)
	}
	err = o.change(context.WithoutCancel(ctx), p, func(ctx context.Context, tx pgx.Tx, _ string) (err error) {
		child, err = o.createChild(ctx, tx, p, name, ownerEmail)
		return err
	})
	if err != nil {
		return uuid.Nil, err
	}
	return child, nil
}

// countChild counts one more child of the parent and its invitation to ownerEmail; the
// counts commit on their own. A refused caller and a refused organization come before them
// and cost no letter. A child never gets children (organization_parent_check), so it is
// asked here alone.
func (o hostOrgs) countChild(ctx context.Context, p principal.Principal, name, ownerEmail string) error {
	if err := o.read(ctx, p, func(tx pgx.Tx) error {
		nested, err := instance.IsChild(ctx, tx, p.OrgID)
		if err == nil && nested {
			err = errNoGrandchildren
		}
		if err != nil {
			return err
		}
		return o.cfg.Identity.CheckCreateOrganization(ctx, tx, name)
	}); err != nil {
		return err
	}
	ok, err := rate.Allow(ctx, o.cfg.Pool, "msp_create:"+p.OrgID.String(), childCreateLimit, childCreateWindow)
	if err != nil {
		return err
	}
	if !ok {
		return errManyChildren
	}
	return o.cfg.Identity.AllowOwnerInvite(ctx, ownerEmail)
}

// createChild makes the child of p's organization with the events in the three journals.
func (o hostOrgs) createChild(ctx context.Context, tx pgx.Tx, p principal.Principal, name, ownerEmail string) (uuid.UUID, error) {
	child, err := o.cfg.Identity.CreateOrganization(ctx, tx, name, uuid.Nil)
	if err != nil {
		return uuid.Nil, err
	}
	if err := instance.SetParent(ctx, tx, child, p.OrgID); err != nil {
		return uuid.Nil, err
	}
	if err := o.cfg.Identity.InviteOwner(clientip.Hide(ctx), tx, child, ownerEmail); err != nil {
		return uuid.Nil, err
	}
	if err := auditChild(ctx, tx, p, p.OrgID, "msp.child.create", child,
		map[string]any{"child_id": child, "name": name, "owner_email": ownerEmail}); err != nil {
		return uuid.Nil, err
	}
	return child, instance.AuditOrgCreate(ctx, tx, p, child, name, &p.OrgID)
}

func (o hostOrgs) Children(ctx context.Context, parentID uuid.UUID) ([]sdk.OrgInfo, error) {
	p, err := adminOfParent(ctx, parentID)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	var out []sdk.OrgInfo
	err = o.read(ctx, p, func(tx pgx.Tx) error {
		children, err := instance.Children(ctx, tx, parentID)
		if err != nil {
			return err
		}
		ids := make([]uuid.UUID, len(children))
		for i, c := range children {
			ids[i] = c.ID
		}
		quotas, err := limits.List(ctx, tx, ids)
		if err != nil {
			return err
		}
		out = make([]sdk.OrgInfo, len(children))
		for i, c := range children {
			out[i] = sdk.OrgInfo{ID: c.ID, Name: c.Name, State: c.State, CreatedAt: c.CreatedAt, Limits: quotas[c.ID], Owned: c.Owned, MSPAccess: c.MSPAccess}
		}
		return nil
	})
	return out, err
}

func (o hostOrgs) InviteOwner(ctx context.Context, childID uuid.UUID, email string) error {
	p, err := parentAdmin(ctx)
	if err != nil {
		return apperr.ToConnect(err)
	}
	email = strings.ToLower(strings.TrimSpace(email))
	// Before the count, and once more with the change: a refused call costs no letter.
	if err := o.read(ctx, p, func(tx pgx.Tx) error {
		if _, err := instance.GetChild(ctx, tx, p.OrgID, childID); err != nil {
			return err
		}
		return o.cfg.Identity.CheckReinvite(ctx, tx, childID)
	}); err != nil {
		return err
	}
	if err := o.cfg.Identity.AllowOwnerInvite(ctx, email); err != nil {
		return apperr.ToConnect(err)
	}
	return o.change(context.WithoutCancel(ctx), p, func(ctx context.Context, tx pgx.Tx, _ string) error {
		child, err := instance.GetChild(ctx, tx, p.OrgID, childID)
		if err != nil {
			return err
		}
		if err := o.cfg.Identity.ReinviteOwner(clientip.Hide(ctx), tx, childID, email); err != nil {
			return err
		}
		return auditChild(ctx, tx, p, p.OrgID, "msp.child.invite", childID,
			map[string]any{"child_id": childID, "name": child.Name, "owner_email": email})
	})
}

func (o hostOrgs) SetLimit(ctx context.Context, childID uuid.UUID, limit sdk.Limit, value int64) error {
	p, err := parentAdmin(ctx)
	if err == nil && !parentSettable[limit] {
		err = fmt.Errorf("limit not settable: %s: %w", limit, apperr.ErrInvalidArgument)
	}
	if err != nil {
		return apperr.ToConnect(err)
	}
	return o.change(ctx, p, func(ctx context.Context, tx pgx.Tx, parent string) error {
		child, err := instance.GetChild(ctx, tx, p.OrgID, childID)
		if err != nil {
			return err
		}
		if err := orgstate.LockNotDeleted(ctx, tx, childID); err != nil {
			return err
		}
		if err := limits.Set(ctx, tx, childID, limit, value, "msp:"+p.UserID.String()); err != nil {
			return err
		}
		var stored *int64 // nil: the quota is gone
		if value >= 0 {
			stored = &value
		}
		if err := auditChild(clientip.Hide(ctx), tx, p, childID, "org_limit.set", childID,
			map[string]any{"limit": limit, "value": stored, "msp_parent_org_id": p.OrgID, "msp_parent_org_name": parent}); err != nil {
			return err
		}
		return auditChild(ctx, tx, p, p.OrgID, "msp.child.limit", childID,
			map[string]any{"child_id": childID, "name": child.Name, "limit": limit, "value": stored})
	})
}

// parentAdmin is the caller, as far as the principal tells: an owner or admin who is
// neither an agent nor there for support. change and read ask the database again.
func parentAdmin(ctx context.Context) (principal.Principal, error) {
	p, err := principal.Require(ctx)
	switch {
	case err != nil:
		return p, err
	case p.IsAgent():
		return p, fmt.Errorf("not allowed for agent tokens: %w", apperr.ErrPermissionDenied)
	case p.SupportRequestID != nil:
		return p, fmt.Errorf("not allowed during support access: %w", apperr.ErrPermissionDenied)
	case !p.Manager():
		return p, errNotParentAdmin
	}
	return p, nil
}

// adminOfParent is parentAdmin for a call that names the parent.
func adminOfParent(ctx context.Context, parentID uuid.UUID) (principal.Principal, error) {
	p, err := parentAdmin(ctx)
	if err == nil && parentID != p.OrgID {
		err = errNotParentAdmin
	}
	return p, err
}

// read runs fn in a transaction in which p is an admin of the parent. A parent that is not
// active sees its children too.
func (o hostOrgs) read(ctx context.Context, p principal.Principal, fn func(tx pgx.Tx) error) error {
	return apperr.Busy(dbx.System(ctx, o.cfg.Pool, dbx.ReasonModule, func(tx pgx.Tx) error {
		if _, err := parentName(ctx, tx, p); err != nil {
			return err
		}
		return fn(tx)
	}))
}

// change runs fn, which gets the name of the parent, for p in one transaction of at most
// orgsWait. The locks come in the order of the product: the account of p, the parent,
// which must be active and stays so, then those of fn in the child.
func (o hostOrgs) change(ctx context.Context, p principal.Principal, fn func(ctx context.Context, tx pgx.Tx, parent string) error) error {
	return apperr.Busy(dbx.System(ctx, o.cfg.Pool, dbx.ReasonModule, func(tx pgx.Tx) error {
		tx = dbx.Within(tx, orgsWait)
		account, err := tx.Exec(ctx, "SELECT FROM users WHERE id = $1 FOR KEY SHARE", p.UserID)
		if err != nil {
			return err
		}
		if account.RowsAffected() == 0 {
			return errNotParentAdmin
		}
		if err := orgstate.RequireActive(ctx, tx, p.OrgID); err != nil {
			return err
		}
		parent, err := parentName(ctx, tx, p)
		if err != nil {
			return err
		}
		return fn(ctx, tx, parent)
	}))
}

// parentName is the name of the organization of p, who must be an enabled owner or admin
// of it by an ordinary membership now: the request can have waited.
func parentName(ctx context.Context, tx pgx.Tx, p principal.Principal) (name string, err error) {
	err = tx.QueryRow(ctx, `SELECT o.name FROM organization o JOIN membership m ON m.org_id = o.id
		WHERE o.id = $1 AND m.user_id = $2 AND m.role IN ('owner', 'admin') AND m.disabled_at IS NULL AND m.support_request_id IS NULL`,
		p.OrgID, p.UserID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNotParentAdmin
	}
	return name, err
}

// auditChild records in org what p did to child.
func auditChild(ctx context.Context, tx pgx.Tx, p principal.Principal, org uuid.UUID, action string, child uuid.UUID, data map[string]any) error {
	return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &org, ActorUserID: &p.UserID, ActorKind: "user", Action: action,
		TargetType: "organization", TargetID: child.String(), IP: clientip.From(ctx), Data: data})
}
