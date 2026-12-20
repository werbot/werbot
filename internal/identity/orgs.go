package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

var (
	// errOrgNotFound is one answer for an organization the user is no member
	// of and for one that does not exist.
	errOrgNotFound = fmt.Errorf("organization not found: %w", apperr.ErrNotFound)

	errCookieRequired = fmt.Errorf("cookie session required: %w", apperr.ErrPermissionDenied)

	// ErrSwitchMFARequired refuses a switch of a session that passed no second
	// factor although the user has one: CompleteStepUp first.
	ErrSwitchMFARequired = fmt.Errorf("mfa required: %w", apperr.ErrFailedPrecondition)
	// ErrSwitchRestricted refuses every other organization to a session bound
	// to its own (Principal.IdPBound), also one that does not exist.
	ErrSwitchRestricted = fmt.Errorf("sign in again to open another organization: %w", apperr.ErrFailedPrecondition)
)

// MyOrganization is an organization the caller may open. State is "active".
// SSOMethods are its identity providers when the caller's role signs in only
// through them.
type MyOrganization struct {
	ID                uuid.UUID
	Name, Role, State string
	SSOMethods        []LoginMethod
}

// MyOrganizations answers ListMyOrganizations. CanCreate: the caller may create
// an organization of their own. Restricted: the session stays in its organization.
type MyOrganizations struct {
	Organizations         []MyOrganization
	CanCreate, Restricted bool
}

// ListMyOrganizations returns the organizations where the caller's membership
// is enabled, by name. A session bound to its organization (Principal.IdPBound)
// sees that one alone and creates none.
func (s *Service) ListMyOrganizations(ctx context.Context) (MyOrganizations, error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return MyOrganizations{}, err
	}
	out := MyOrganizations{Restricted: p.IdPBound}
	var rows []dbq.ListUserOrganizationsRow
	err = dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		st := newStore(tx)
		arg := dbq.ListUserOrganizationsParams{UserID: p.UserID}
		if p.IdPBound {
			arg.OnlyOrgID = &p.OrgID
		}
		if rows, err = st.ListUserOrganizations(ctx, arg); err != nil {
			return err
		}
		out.CanCreate, err = mayCreateOrganization(ctx, st, p)
		return err
	})
	if err != nil {
		return MyOrganizations{}, err
	}
	for _, r := range rows {
		o := MyOrganization{ID: r.ID, Name: r.Name, Role: r.Role, State: "active"}
		if r.SsoEnforced && r.Role != principal.RoleOwner {
			if o.SSOMethods, err = s.orgIdPs(ctx, r.ID); err != nil {
				return MyOrganizations{}, err
			}
		}
		out.Organizations = append(out.Organizations, o)
	}
	return out, nil
}

// mayCreateOrganization tells in advance what OrganizationService.CreateOrganization
// (internal/instance) decides, except for its rate limit.
func mayCreateOrganization(ctx context.Context, st *dbq.Queries, p principal.Principal) (bool, error) {
	switch {
	case p.IdPBound:
		return false, nil
	case p.InstanceAdmin:
		return true, nil
	}
	return st.UsersMayCreateOrgs(ctx)
}

// SwitchOrganization opens a session of the caller in orgID, ends the current
// one and returns the new token; the caller's own organization changes nothing
// and returns "". Only a cookie session switches. The policy of orgID applies
// as at a password login: a disabled member is ErrMembershipDisabled, one who
// must use its identity provider ErrSSORequired. The new session keeps the time
// of the last second factor, which a user with a factor needs
// (ErrSwitchMFARequired). Open sessions through a gateway go on.
func (s *Service) SwitchOrganization(ctx context.Context, orgID uuid.UUID, userAgent string) (string, error) {
	p, err := principal.Require(ctx)
	switch {
	case err != nil:
		return "", err
	case p.AuthMethod != principal.AuthMethodCookie:
		return "", errCookieRequired
	case orgID == p.OrgID:
		return "", nil
	case p.IdPBound:
		return "", ErrSwitchRestricted
	}
	var token string
	err = dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		token, err = s.switchSession(ctx, tx, p, orgID, userAgent)
		return err
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// switchSession is SwitchOrganization's effect in tx. The old session is
// deleted last: whatever ended it meanwhile is waited for and refuses the switch.
func (s *Service) switchSession(ctx context.Context, tx pgx.Tx, p principal.Principal, orgID uuid.UUID, userAgent string) (string, error) {
	st := newStore(tx)
	if err := lockSwitchTarget(ctx, st, orgID, p.UserID); err != nil {
		return "", err
	}
	if p.MFAAt == nil {
		if has, err := st.HasFactor(ctx, p.UserID); err != nil {
			return "", err
		} else if has {
			return "", ErrSwitchMFARequired
		}
	}
	token, err := s.createSession(ctx, st, p.UserID, orgID, false, userAgent)
	if err != nil {
		return "", err
	}
	n, err := st.ReplaceSession(ctx, dbq.ReplaceSessionParams{OldID: p.SessionID, OrgID: p.OrgID, TokenHash: hashSecret(token)})
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", apperr.ErrUnauthenticated
	}
	return token, writeLoginAudit(ctx, tx, orgID, p.UserID, map[string]any{"method": "switch"})
}

// lockSwitchTarget is lockPasswordLogin that tells a missing membership from a
// disabled one. LockUser comes first: a new password or email ends the sessions
// of the user it sees, so it waits for a switch, or the switch for it. Password
// logins wait for neither.
func lockSwitchTarget(ctx context.Context, st *dbq.Queries, orgID, userID uuid.UUID) error {
	if err := st.LockUser(ctx, userID); err != nil {
		return err
	}
	err := lockPasswordLogin(ctx, st, orgID, userID)
	if errors.Is(err, ErrMembershipDisabled) {
		if _, merr := st.GetMemberRole(ctx, dbq.GetMemberRoleParams{OrgID: orgID, UserID: userID}); errors.Is(merr, pgx.ErrNoRows) {
			return errOrgNotFound
		} else if merr != nil {
			return merr
		}
	}
	return err
}
