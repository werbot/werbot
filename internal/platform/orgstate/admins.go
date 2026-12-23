package orgstate

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// LockInstallation makes tx wait for another deletion of an organization or of the
// account of an instance admin, so that two of them never leave nobody to manage
// the installation (AdminRemains). It comes before every other lock of tx.
func LockInstallation(ctx context.Context, tx pgx.Tx) error {
	tag, err := tx.Exec(ctx, "SELECT FROM installation FOR UPDATE")
	if err == nil && tag.RowsAffected() != 1 {
		err = errors.New("no row")
	}
	if err != nil {
		return fmt.Errorf("orgstate: lock installation: %w", err)
	}
	return nil
}

// AdminRemains reports whether somebody can still manage the installation without
// the user exceptUser and without the organization exceptOrg (uuid.Nil: without
// none). That takes an instance admin with an enabled membership in an organization
// that is not deleted, and there the role owner or a sign-in with a password: with
// sso_enforced the others sign in through the provider, and such a session can be
// bound to the organization and then manages no installation. tx runs as
// werbot_system and has LockInstallation.
func AdminRemains(ctx context.Context, tx pgx.Tx, exceptUser, exceptOrg uuid.UUID) (remains bool, err error) {
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM membership m JOIN users u ON u.id = m.user_id
			JOIN organization o ON o.id = m.org_id JOIN org_setting s ON s.org_id = m.org_id
		WHERE u.instance_admin AND m.disabled_at IS NULL AND o.state <> 'pending_deletion'
			AND (m.role = 'owner' OR NOT s.sso_enforced) AND u.id <> $1 AND o.id <> $2)`, exceptUser, exceptOrg).Scan(&remains); err != nil {
		return false, fmt.Errorf("orgstate: look for an instance admin: %w", err)
	}
	return remains, nil
}
