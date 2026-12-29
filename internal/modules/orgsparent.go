package modules

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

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
