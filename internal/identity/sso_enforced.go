package identity

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// LoginMethod is one way to sign in. Kind "sso" is the identity provider
// IdPID of the kind IdPKind ("oidc" or a connector's); Password marks a
// provider that signs in with a login and password form.
type LoginMethod struct {
	Kind          string
	IdPID         uuid.UUID //nolint:revive // name fixed by contract
	Name, IdPKind string    //nolint:revive // name fixed by contract
	Password      bool
}

// orgIdPs lists the enabled identity providers of orgID, sorted by name, then
// id: the OIDC ones and those of the licensed module connectors. A connector
// that fails is logged and skipped. Not for use inside a transaction: a
// connector may open its own.
func (s *Service) orgIdPs(ctx context.Context, orgID uuid.UUID) ([]LoginMethod, error) { //nolint:revive // name fixed by contract
	var out []LoginMethod
	err := dbx.InOrgReadOnly(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		rows, err := newStore(tx).ListOrgIdPs(ctx, orgID)
		for _, r := range rows {
			out = append(out, LoginMethod{Kind: "sso", IdPID: r.ID, Name: r.Name, IdPKind: "oidc"})
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list identity providers: %w", err)
	}
	for _, c := range s.cfg.Connectors.All() {
		infos, err := c.List(ctx, orgID)
		if err != nil {
			s.logger().Warn("identity provider list failed", "kind", c.Kind(), "org_id", orgID, "err", err)
			continue
		}
		for _, i := range infos {
			out = append(out, LoginMethod{Kind: "sso", IdPID: i.ID, Name: i.Name, IdPKind: c.Kind(), Password: i.Password})
		}
	}
	slices.SortFunc(out, func(a, b LoginMethod) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.IdPID.String(), b.IdPID.String()))
	})
	return out, nil
}

// checkSSOUpdate refuses an update that turns sso_enforced on while orgID has
// no enabled identity provider. The last one may go later: then members stay
// out and an owner turns the setting off.
func (s *Service) checkSSOUpdate(ctx context.Context, orgID uuid.UUID, in OrgSettings, paths []string) error {
	if !in.SSOEnforced || !slices.Contains(paths, "sso_enforced") {
		return nil
	}
	idps, err := s.orgIdPs(ctx, orgID)
	if err == nil && len(idps) == 0 {
		return fmt.Errorf("sso_enforced requires an enabled identity provider: %w", apperr.ErrFailedPrecondition)
	}
	return err
}

// writeSSOEnforced changes the setting from was to on. Turning it on ends the
// cookie sessions of the organization's members other than owners, however
// they were opened, except the caller's; CLI sessions live until they expire.
// The caller holds the org_setting row (LockOrgSettings).
func writeSSOEnforced(ctx context.Context, st *dbq.Queries, p principal.Principal, was, on bool) error {
	if was == on {
		return nil
	}
	if err := st.SetSSOEnforced(ctx, dbq.SetSSOEnforcedParams{OrgID: p.OrgID, SsoEnforced: on}); err != nil || !on {
		return err
	}
	return st.DeleteNonOwnerSessions(ctx, dbq.DeleteNonOwnerSessionsParams{OrgID: p.OrgID, KeepID: p.SessionID})
}

// ErrSSORequired refuses a session that no identity provider vouched for in an
// organization that lets the member's role sign in only through its own.
var ErrSSORequired = fmt.Errorf("organization requires sso: %w", apperr.ErrFailedPrecondition)

// lockPasswordLogin is lockLoginMember for a session a password opens: a member
// who must use the identity provider of orgID is ErrSSORequired. A password opens no
// temporary membership (SwitchOrganization does): ErrMembershipDisabled.
func lockPasswordLogin(ctx context.Context, st *dbq.Queries, orgID, userID uuid.UUID) error {
	m, err := lockLoginMember(ctx, st, orgID, userID, uuid.Nil)
	if err == nil && m.Support {
		err = ErrMembershipDisabled
	}
	if err != nil {
		return err
	}
	return refuseSSO(ctx, st, orgID, m.Role)
}

// refuseSSO is ErrSSORequired when ssoRequired says so.
func refuseSSO(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, role string) error {
	if sso, err := ssoRequired(ctx, st, orgID, role); err != nil || !sso {
		return err
	}
	return ErrSSORequired
}

// ssoRequired reports whether a member of orgID with role may open a session
// there only through the identity provider. It holds the setting until the
// transaction ends: ask before the session is created, in its transaction.
// The caller holds role: that transaction locked or inserted the membership
// row it comes from, else a demotion could commit in between. Without the setting the
// purge of the organization has begun: orgstate.ErrPurging.
func ssoRequired(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, role string) (bool, error) {
	if role == principal.RoleOwner {
		return false, nil
	}
	sso, err := st.LockSSOEnforced(ctx, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = orgstate.ErrPurging
	}
	return sso, err
}

// endFormerOwnerSessions ends the cookie sessions of userID in orgID when the
// role changes from owner to one that may sign in only through the identity
// provider: a password may have opened them. The caller has written the role.
func endFormerOwnerSessions(ctx context.Context, st *dbq.Queries, orgID, userID uuid.UUID, from, to string) error {
	if from != principal.RoleOwner {
		return nil
	}
	sso, err := ssoRequired(ctx, st, orgID, to)
	if err != nil || !sso {
		return err
	}
	_, err = st.DeleteOrgUserSessions(ctx, dbq.DeleteOrgUserSessionsParams{OrgID: orgID, UserID: userID})
	return err
}
