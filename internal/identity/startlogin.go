package identity

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/domainname"
	"github.com/werbot/werbot/internal/platform/principal"
)

// StartLogin returns the ways to sign in with email: the identity providers of
// the organization that verified the domain of the email, else of the only
// organization of the installation, and the password. With sso_enforced the
// password is left out while there is a provider; an owner's password still
// works. Any other email gets the password alone.
//
// The answer, and the work behind it, depend on the domain only, never on an
// account: nothing here may read a user or a membership.
func (s *Service) StartLogin(ctx context.Context, email string) ([]LoginMethod, error) {
	if err := s.limitLoginIP(ctx); err != nil {
		return nil, err
	}
	org, idps, err := s.domainProviders(ctx, domainname.OfEmail(normalizeEmail(email)))
	if err != nil || org.SsoEnforced && len(idps) > 0 {
		return idps, err
	}
	return append(idps, LoginMethod{Kind: "password"}), nil
}

// LoginProviders lists the enabled identity providers of the caller's
// organization; without a session those of the only organization of the
// installation, and none when it has several.
func (s *Service) LoginProviders(ctx context.Context) ([]LoginMethod, error) {
	if p, ok := principal.From(ctx); ok {
		return s.orgIdPs(ctx, p.OrgID)
	}
	_, idps, err := s.domainProviders(ctx, "")
	return idps, err
}

// domainProviders finds the organization an email with domain signs in to, before
// the user is known, and its enabled identity providers; none of either
// without such an organization.
func (s *Service) domainProviders(ctx context.Context, domain string) (org dbq.GetLoginOrgRow, idps []LoginMethod, err error) {
	err = dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		org, err = newStore(tx).GetLoginOrg(ctx, domain)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return org, nil, nil
	}
	if err != nil {
		return org, nil, err
	}
	idps, err = s.orgIdPs(ctx, org.OrgID)
	return org, idps, err
}
