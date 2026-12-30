package orgstate

import (
	"context"
	"errors"
	"fmt"
	"strings"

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

// AdminByEmail is the instance admin whom an operator names in a shell for a change of the
// installation; nobody else is apperr.ErrPermissionDenied. Call it like RequireAdmin.
func AdminByEmail(ctx context.Context, tx pgx.Tx, email string) (id uuid.UUID, err error) {
	err = tx.QueryRow(ctx, "SELECT id FROM users WHERE lower(email) = lower($1) AND instance_admin", strings.TrimSpace(email)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return id, fmt.Errorf("%q is not the email of an instance admin: %w", email, apperr.ErrPermissionDenied)
	}
	if err != nil {
		return id, fmt.Errorf("orgstate: look for the instance admin: %w", err)
	}
	return id, nil
}

// activeMembers are the people whose account works in an organization: they have accepted
// the invitation, which makes the membership, and it is not disabled. A temporary
// membership of support does not count: it ends by itself. An account has no state of its
// own. One with a password signs in with it (byPassword), one without came through a
// provider or SCIM and signs in through the provider. A passkey or an SSH key alone opens
// no session.
const activeMembers = ` membership m JOIN users u ON u.id = m.user_id JOIN organization o ON o.id = m.org_id
	WHERE m.disabled_at IS NULL AND m.support_request_id IS NULL`

// byPassword: a member m with the account u signs in to the organization with a password,
// which sso_enforced leaves to owners only.
const byPassword = `u.password_hash <> ''
	AND (m.role = 'owner' OR NOT EXISTS (SELECT 1 FROM org_setting s WHERE s.org_id = m.org_id AND s.sso_enforced))`

// elsewhere: in an organization other than $1 that is not being deleted.
const elsewhere = " AND o.state <> 'pending_deletion' AND o.id <> $1"

// OwnerRemains reports whether an organization other than exceptOrg that is not being
// deleted has an active owner (activeMembers). Unlike OwnerSignsIn, which looks at one
// organization, it does not ask for a password or a provider. Unlike AdminRemains it takes a
// session that is bound to the organization too: it is enough to work there, though
// not to manage the installation. tx runs as werbot_system and has LockInstallation;
// the last enabled owner of an organization keeps the role, the membership and the
// account meanwhile: internal/identity refuses the change of the role and the removal
// (ensureNotLastOwner), the disabling (lockMember) and the deletion of the account
// (ensureNotSoleOwner).
func OwnerRemains(ctx context.Context, tx pgx.Tx, exceptOrg uuid.UUID) (remains bool, err error) {
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM"+activeMembers+elsewhere+" AND m.role = 'owner')", exceptOrg).Scan(&remains); err != nil {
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
	var others []member // who may manage by a verified domain
	rows, _ := tx.Query(ctx, `SELECT m.user_id, m.org_id, u.email, `+byPassword+`
			OR NOT EXISTS (SELECT 1 FROM organization x WHERE x.id <> m.org_id)
		FROM`+activeMembers+elsewhere+" AND u.instance_admin", exceptOrg)
	var m member
	var manages bool
	if _, err := pgx.ForEachRow(rows, []any{&m.user, &m.org, &m.email, &manages}, func() error {
		if manages {
			managers[m.user] = true
			return nil
		}
		others = append(others, m)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("orgstate: look for an instance admin: %w", err)
	}
	vouched, err := vouchedFor(ctx, tx, others)
	if err != nil {
		return nil, err
	}
	for _, m := range vouched {
		managers[m.user] = true
	}
	return managers, nil
}

// member is an account in an organization.
type member struct {
	user, org uuid.UUID
	email     string
}

// vouchedFor returns those of ms whose organization verified the domain of the email. The
// session that a provider of that organization opens for them is not bound to it
// (CreateSession of internal/identity).
func vouchedFor(ctx context.Context, tx pgx.Tx, ms []member) ([]member, error) {
	var users, orgs []uuid.UUID
	var emails, domains []string
	for _, m := range ms {
		users, orgs = append(users, m.user), append(orgs, m.org)
		emails, domains = append(emails, m.email), append(domains, domainname.OfEmail(m.email))
	}
	rows, _ := tx.Query(ctx, `SELECT a.user_id, a.org_id, a.email FROM org_domain d JOIN unnest($1::uuid[], $2::uuid[], $3::text[], $4::text[]) AS a (user_id, org_id, email, domain)
		ON a.org_id = d.org_id AND a.domain = d.domain WHERE d.verified_at IS NOT NULL`, users, orgs, emails, domains)
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (m member, err error) { return m, r.Scan(&m.user, &m.org, &m.email) })
	if err != nil {
		return nil, fmt.Errorf("orgstate: look for a verified domain: %w", err)
	}
	return out, nil
}
