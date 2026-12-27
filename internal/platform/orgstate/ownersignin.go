package orgstate

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// OwnerSignsIn reports whether an active owner (activeMembers) of orgID other than
// exceptUser (uuid.Nil: nobody) can sign in to it. Unlike OwnerRemains it looks at this
// one organization, whatever its state, and asks how: with a password, which an owner
// keeps under sso_enforced; through a provider of orgID; or through a provider of another
// organization of the owner that verified the domain of the email, for that session may
// switch to orgID (SwitchOrganization of internal/identity). One that is being deleted
// (elsewhere) does not count: the way ends with it.
//
// hasProvider reports whether an organization has an enabled provider that its plan has and
// that takes somebody with one of emails, in tx; it is asked only when no owner has a
// password. A provider that does not answer at the moment counts, and so does one that no
// owner has used yet: nobody can know before they try. An error means that the answer is
// not known.
//
// tx runs as werbot_system and holds the owners of orgID.
func OwnerSignsIn(ctx context.Context, tx pgx.Tx, orgID, exceptUser uuid.UUID,
	hasProvider func(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, emails []string) (bool, error)) (bool, error) {
	const owners = activeMembers + " AND m.role = 'owner' AND m.org_id = $1 AND m.user_id <> $2"
	var emails []string
	var password bool
	if err := tx.QueryRow(ctx, "SELECT coalesce(array_agg(u.email), '{}'), coalesce(bool_or("+byPassword+"), false) FROM"+owners, orgID, exceptUser).
		Scan(&emails, &password); err != nil {
		return false, fmt.Errorf("orgstate: look for an owner who signs in: %w", err)
	}
	if len(emails) == 0 || password {
		return password, nil
	}
	if ok, err := hasProvider(ctx, tx, orgID, emails); err != nil || ok {
		return ok, err
	}
	rows, _ := tx.Query(ctx, "SELECT m.user_id, m.org_id, u.email FROM"+activeMembers+elsewhere+`
		AND m.user_id IN (SELECT m.user_id FROM`+owners+")", orgID, exceptUser)
	homes, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (m member, err error) { return m, r.Scan(&m.user, &m.org, &m.email) })
	if err != nil {
		return false, fmt.Errorf("orgstate: look for the other organizations of the owners: %w", err)
	}
	if homes, err = vouchedFor(ctx, tx, homes); err != nil {
		return false, err
	}
	for _, home := range homes {
		if ok, err := hasProvider(ctx, tx, home.org, []string{home.email}); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}
