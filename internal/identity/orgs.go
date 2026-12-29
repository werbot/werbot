package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

var (
	// errOrgNotFound is one answer for an organization the user is no member
	// of and for one that does not exist.
	errOrgNotFound = fmt.Errorf("organization not found: %w", apperr.ErrNotFound)

	errCookieRequired = fmt.Errorf("cookie session required: %w", apperr.ErrPermissionDenied)

	// ErrSwitchMFARequired refuses a switch of a session that passed no second
	// factor although the user has one, or, as a temporary member, none within
	// FreshMFAWindow: CompleteStepUp first.
	ErrSwitchMFARequired = fmt.Errorf("mfa required: %w", apperr.ErrFailedPrecondition)
	// ErrSwitchRestricted refuses every other organization to a session bound
	// to its own (Principal.IdPBound), also one that does not exist, and one
	// temporary membership to the session of another.
	ErrSwitchRestricted = fmt.Errorf("sign in again to open another organization: %w", apperr.ErrFailedPrecondition)
)

// MyOrganization is an organization the caller may open. State is one of
// orgstate. SSOMethods are its identity providers when the caller's role signs
// in only through them; a temporary member needs none. ParentID is nil at the top level.
type MyOrganization struct {
	ID                uuid.UUID
	Name, Role, State string
	ParentID          *uuid.UUID
	SSOMethods        []LoginMethod
}

// MyOrganizations answers ListMyOrganizations. CanCreate: the caller may create
// an organization of their own. Restricted: the session stays in its organization.
type MyOrganizations struct {
	Organizations         []MyOrganization
	CanCreate, Restricted bool
}

// ListMyOrganizations returns the organizations where the caller's membership
// is enabled and not expired, by name. A session bound to its organization
// (Principal.IdPBound) sees that one alone and creates none.
func (s *Service) ListMyOrganizations(ctx context.Context) (MyOrganizations, error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return MyOrganizations{}, err
	}
	out := MyOrganizations{Restricted: p.IdPBound}
	var rows []dbq.ListUserOrganizationsRow
	err = dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		st := newStore(tx)
		if rows, err = st.ListUserOrganizations(ctx, dbq.ListUserOrganizationsParams{UserID: p.UserID, OnlyOrgID: boundOrg(p)}); err != nil {
			return err
		}
		out.CanCreate, err = mayCreateOrganization(ctx, st, p)
		return err
	})
	if err != nil {
		return MyOrganizations{}, err
	}
	for _, r := range rows {
		o := MyOrganization{ID: r.ID, Name: r.Name, Role: r.Role, State: r.State, ParentID: r.ParentID}
		if r.SsoEnforced && r.Role != principal.RoleOwner && !r.Support {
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
// (ErrSwitchMFARequired). A temporary member of orgID has no account at its
// identity provider: they need none, but always a fresh second factor and a session
// in an organization of their own, else ErrSwitchRestricted. No sign-in opens a
// temporary membership, only this. Open sessions through a gateway go on. A user
// makes SwitchPerUser switches a minute; the refusals above that need no
// organization do not count.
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
	if err := s.limit(ctx, "switch:"+p.UserID.String(), SwitchPerUser, time.Minute); err != nil {
		return "", err
	}
	var token string
	err = s.signIn(ctx, p.UserID, orgstate.ShareAccount, func(ctx context.Context, tx pgx.Tx) (err error) {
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
	support, err := lockSwitchTarget(ctx, st, orgID, p)
	if err != nil {
		return "", err
	}
	if support && p.SupportRequestID != nil {
		return "", ErrSwitchRestricted
	}
	if err := checkSwitchMFA(ctx, st, p, support); err != nil {
		return "", err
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

// checkSwitchMFA is ErrSwitchMFARequired unless the session of p has the second
// factor that the switch needs; support: p is a temporary member of the target.
func checkSwitchMFA(ctx context.Context, st *dbq.Queries, p principal.Principal, support bool) error {
	switch {
	case support && !(mfaState{FreshAt: p.MFAAt}).fresh(p):
		return ErrSwitchMFARequired
	case p.MFAAt != nil:
		return nil
	}
	has, err := st.HasFactor(ctx, p.UserID)
	if err == nil && has {
		err = ErrSwitchMFARequired
	}
	return err
}

// lockSwitchTarget is lockLoginMember that tells a missing or expired membership
// from a disabled one and, but for a temporary member (support), asks for the
// identity provider as at a password login.
func lockSwitchTarget(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, p principal.Principal) (support bool, err error) {
	m, err := lockLoginMember(ctx, st, orgID, p.UserID, p.SessionID)
	if errors.Is(err, ErrMembershipDisabled) {
		if _, merr := st.GetMemberRole(ctx, dbq.GetMemberRoleParams{OrgID: orgID, UserID: p.UserID}); errors.Is(merr, pgx.ErrNoRows) {
			return false, errOrgNotFound
		} else if merr != nil {
			return false, merr
		}
	}
	if err != nil || m.Support {
		return m.Support, err
	}
	return false, refuseSSO(ctx, st, orgID, m.Role)
}
