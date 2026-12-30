package orglife

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// lockedOrg is a row of organization that the transaction holds.
type lockedOrg struct {
	id          uuid.UUID
	name, state string
	purging     bool
	// ownerRestores: who asked for the deletion has the role owner, or nobody did,
	// because the organization was idle. It is false after a deletion by an instance
	// admin, whoever that is, and when the account is gone: deleted_by is NULL then.
	ownerRestores bool
}

// lockOrg locks the row of orgID as a start of an export does (exportDue).
func lockOrg(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) (lockedOrg, error) {
	o := lockedOrg{id: orgID}
	err := tx.QueryRow(ctx, `SELECT name, state, purge_started_at IS NOT NULL,
			EXISTS (SELECT 1 FROM membership m WHERE m.org_id = o.id AND m.user_id = o.deleted_by AND m.role = 'owner')
				OR coalesce(purge_report->>'reason' = 'idle', false)
		FROM organization o WHERE id = $1 FOR NO KEY UPDATE OF o`, orgID).Scan(&o.name, &o.state, &o.purging, &o.ownerRestores)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, errOrgNotFound
	}
	if err != nil {
		return o, fmt.Errorf("orglife: lock organization: %w", err)
	}
	return o, nil
}

// lockAsOwner is lockOrg of the organization of p, who must still be an enabled
// owner of it: the request can have waited since that was checked.
func lockAsOwner(ctx context.Context, tx pgx.Tx, p principal.Principal) (lockedOrg, error) {
	o, err := lockOrg(ctx, tx, p.OrgID)
	if err != nil {
		return o, err
	}
	return o, still(ctx, tx, apperr.ErrPermissionDenied,
		"SELECT FROM membership WHERE org_id = $1 AND user_id = $2 AND role = 'owner' AND disabled_at IS NULL", p.OrgID, p.UserID)
}

// lockToRestore is lockAsOwner for a restore by p. A limit counts what the account
// owns, so the account is locked then, before the organization.
func lockToRestore(ctx context.Context, tx pgx.Tx, p principal.Principal, limited bool) (lockedOrg, error) {
	if limited {
		if err := still(ctx, tx, apperr.ErrPermissionDenied, "SELECT FROM users WHERE id = $1 FOR NO KEY UPDATE", p.UserID); err != nil {
			return lockedOrg{}, err
		}
	}
	return lockAsOwner(ctx, tx, p)
}

// lockAsAdmin is lockOrg for admin, who must still be an instance admin.
func lockAsAdmin(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, admin principal.Principal) (lockedOrg, error) {
	o, err := lockOrg(ctx, tx, orgID)
	if err != nil {
		return o, err
	}
	return o, still(ctx, tx, errAdminRequired, "SELECT FROM users WHERE id = $1 AND instance_admin", admin.UserID)
}

// still is refused when query has no row.
func still(ctx context.Context, tx pgx.Tx, refused error, query string, args ...any) error {
	tag, err := tx.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("orglife: look for the caller: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return refused
	}
	return nil
}
