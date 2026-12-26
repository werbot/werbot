package orgstate

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/domainname"
)

// LockInstallation makes tx wait for another deletion of an organization or of the
// account of an instance admin, or for another one that takes the right of an instance
// admin away, so that two of them never leave nobody to manage the installation
// (AdminRemains). It comes before every other lock of tx but that of QueueRemoval.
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

// errAdminNoMore refuses a change by somebody who was an instance admin when the call began.
var errAdminNoMore = fmt.Errorf("you are no longer an instance admin: %w", apperr.ErrPermissionDenied)

// RequireAdmin refuses a change of the installation by userID who is no instance admin any
// more, or whose account is gone (apperr.ErrPermissionDenied): the call can have waited
// since the right was checked. Call it in the transaction of the change, after its last
// wait. With LockInstallation nobody takes the right away before tx ends.
func RequireAdmin(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	var admin bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE id = $1 AND instance_admin)", userID).Scan(&admin); err != nil {
		return fmt.Errorf("orgstate: look for the instance admin: %w", err)
	}
	if !admin {
		return errAdminNoMore
	}
	return nil
}

// activeMembers are the people who can sign in to an organization other than $1 that
// is not being deleted: they have accepted the invitation, which makes the membership,
// and it is not disabled. A temporary membership of support does not count: it ends
// by itself. An account has no state of its own. One with a password
// signs in with it, one without came through a provider or SCIM and signs in through
// the provider. Whether that one still works is not asked: those of modules cannot be
// seen here. A passkey or an SSH key alone opens no session.
const activeMembers = ` membership m JOIN users u ON u.id = m.user_id JOIN organization o ON o.id = m.org_id
	WHERE m.disabled_at IS NULL AND m.support_request_id IS NULL AND o.state <> 'pending_deletion' AND o.id <> $1`

// OwnerRemains reports whether an organization other than exceptOrg that is not being
// deleted has an owner who can sign in (activeMembers). Unlike AdminRemains it takes a
// session that is bound to the organization too: it is enough to work there, though
// not to manage the installation. tx runs as werbot_system and has LockInstallation;
// the last enabled owner of an organization keeps the role, the membership and the
// account meanwhile: internal/identity refuses the change of the role and the removal
// (ensureNotLastOwner), the disabling (lockMember) and the deletion of the account
// (ensureNotSoleOwner).
func OwnerRemains(ctx context.Context, tx pgx.Tx, exceptOrg uuid.UUID) (remains bool, err error) {
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM"+activeMembers+" AND m.role = 'owner')", exceptOrg).Scan(&remains); err != nil {
		return false, fmt.Errorf("orgstate: look for an owner: %w", err)
	}
	return remains, nil
}

// AdminRemains reports whether somebody can still manage the installation (Managers)
// without the user exceptUser and without a membership in exceptOrg (uuid.Nil: without
// none). exceptOrg is another organization until its purge ends, so somebody can manage
// the installation meanwhile too. tx runs as werbot_system and has LockInstallation.
func AdminRemains(ctx context.Context, tx pgx.Tx, exceptUser, exceptOrg uuid.UUID) (bool, error) {
	managers, err := Managers(ctx, tx, exceptOrg)
	delete(managers, exceptUser)
	return len(managers) > 0, err
}

// Managers are the instance admins who can manage the installation, each one also
// without the others, and without a membership in exceptOrg (uuid.Nil: without none).
// That takes an instance admin who can sign in to an organization that is not
// being deleted (activeMembers), and there a session that is not bound to it, as
// CreateSession of internal/identity decides: with a password, which sso_enforced
// leaves to owners only, or through the provider when there is no other organization
// or this one verified the domain of the email. tx runs as werbot_system.
func Managers(ctx context.Context, tx pgx.Tx, exceptOrg uuid.UUID) (map[uuid.UUID]bool, error) {
	managers := map[uuid.UUID]bool{}
	var users, orgs []uuid.UUID // who may manage by a verified domain, and where
	var domains []string
	rows, _ := tx.Query(ctx, `SELECT m.user_id, m.org_id, u.email, u.password_hash <> ''
				AND (m.role = 'owner' OR NOT EXISTS (SELECT 1 FROM org_setting s WHERE s.org_id = m.org_id AND s.sso_enforced))
			OR NOT EXISTS (SELECT 1 FROM organization x WHERE x.id <> m.org_id)
		FROM`+activeMembers+" AND u.instance_admin", exceptOrg)
	var user, org uuid.UUID
	var email string
	var manages bool
	if _, err := pgx.ForEachRow(rows, []any{&user, &org, &email, &manages}, func() error {
		if manages {
			managers[user] = true
			return nil
		}
		users, orgs, domains = append(users, user), append(orgs, org), append(domains, domainname.OfEmail(email))
		return nil
	}); err != nil {
		return nil, fmt.Errorf("orgstate: look for an instance admin: %w", err)
	}
	rows, _ = tx.Query(ctx, `SELECT a.user_id FROM org_domain d JOIN unnest($1::uuid[], $2::uuid[], $3::text[]) AS a (user_id, org_id, domain)
		ON a.org_id = d.org_id AND a.domain = d.domain WHERE d.verified_at IS NOT NULL`, users, orgs, domains)
	if _, err := pgx.ForEachRow(rows, []any{&user}, func() error { managers[user] = true; return nil }); err != nil {
		return nil, fmt.Errorf("orgstate: look for a verified domain: %w", err)
	}
	return managers, nil
}
