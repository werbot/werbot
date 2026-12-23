package orgstate

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/domainname"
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
// the user exceptUser and without a membership in exceptOrg (uuid.Nil: without
// none). That takes an instance admin with an enabled membership in an organization
// that is not deleted, and there a sign-in whose session is not bound to it, as
// CreateSession of internal/identity decides: with a password, which sso_enforced
// leaves to owners only, or through the provider when there is no other organization
// or this one verified the domain of the email. exceptOrg is another organization
// until its purge ends, so somebody can manage the installation meanwhile too.
// Whether the provider works is not asked. tx runs as werbot_system and has
// LockInstallation.
func AdminRemains(ctx context.Context, tx pgx.Tx, exceptUser, exceptOrg uuid.UUID) (bool, error) {
	var remains bool
	var orgs []uuid.UUID
	var domains []string
	rows, _ := tx.Query(ctx, `SELECT m.org_id, u.email, u.password_hash <> '' AND (m.role = 'owner' OR NOT s.sso_enforced)
			OR NOT EXISTS (SELECT 1 FROM organization x WHERE x.id <> m.org_id)
		FROM membership m JOIN users u ON u.id = m.user_id
			JOIN organization o ON o.id = m.org_id JOIN org_setting s ON s.org_id = m.org_id
		WHERE u.instance_admin AND m.disabled_at IS NULL AND o.state <> 'pending_deletion' AND u.id <> $1 AND o.id <> $2`, exceptUser, exceptOrg)
	var org uuid.UUID
	var email string
	var manages bool
	if _, err := pgx.ForEachRow(rows, []any{&org, &email, &manages}, func() error {
		remains = remains || manages
		orgs, domains = append(orgs, org), append(domains, domainname.OfEmail(email))
		return nil
	}); err != nil {
		return false, fmt.Errorf("orgstate: look for an instance admin: %w", err)
	}
	if remains {
		return true, nil
	}
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM org_domain d JOIN unnest($1::uuid[], $2::text[]) AS a (org_id, domain)
		ON a.org_id = d.org_id AND a.domain = d.domain WHERE d.verified_at IS NOT NULL)`, orgs, domains).Scan(&remains); err != nil {
		return false, fmt.Errorf("orgstate: look for a verified domain: %w", err)
	}
	return remains, nil
}
