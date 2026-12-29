package modules

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/sdk"
)

func (m *module) Identity() sdk.Identity { return hostIdentity{svc: m.host.cfg.Identity, mod: m.m} }

// hostIdentity is the identity service as modules see it: the methods of
// the sdk with core errors turned into sdk errors.
type hostIdentity struct {
	sdk.Implemented
	svc *identity.Service
	mod sdk.Module // whose mail templates MailOwners takes
}

var _ sdk.Identity = hostIdentity{}

// sdkErrs are the core errors a module can tell apart, most specific first.
var sdkErrs = []struct{ core, sdk error }{
	{identity.ErrLastOwner, sdk.ErrLastOwner},
	{identity.ErrRemoving, sdk.ErrRemoving},
	{identity.ErrNoOwnerSignIn, sdk.ErrNoOwnerSignIn},
	{identity.ErrDomainNotVerified, sdk.ErrDomainNotVerified},
	{orgstate.ErrSuspended, sdk.ErrOrgInactive},
	{orgstate.ErrBlocked, sdk.ErrOrgInactive},
	{orgstate.ErrPendingDeletion, sdk.ErrOrgInactive},
	{orgstate.ErrPurging, sdk.ErrOrgInactive},
	{apperr.ErrNotFound, sdk.ErrNotFound},
	{apperr.ErrAlreadyExists, sdk.ErrAlreadyExists},
	{apperr.ErrInvalidArgument, sdk.ErrInvalidArgument},
}

// sdkErr wraps err in the sdk error of its class, keeping the text and err
// itself; other errors pass as they are.
func sdkErr(err error) error {
	for _, e := range sdkErrs {
		if errors.Is(err, e.core) {
			return fmt.Errorf("%w: %w", e.sdk, err)
		}
	}
	return err
}

func (h hostIdentity) ExternalLogin(ctx context.Context, ref sdk.IdPRef, id sdk.ExternalIdentity, userAgent string) (sdk.LoginResult, error) {
	res, err := h.svc.ExternalLogin(ctx, ref, id, userAgent)
	return res, sdkErr(err)
}

func (h hostIdentity) ChangingMembers(ctx context.Context, orgID uuid.UUID, fn func(ctx context.Context) error) error {
	return h.svc.ChangingMembers(ctx, orgID, fn)
}

func (h hostIdentity) WithdrawProvider(ctx context.Context, orgID, idpID uuid.UUID, fn func(tx pgx.Tx) error) error {
	return sdkErr(h.svc.WithdrawProvider(ctx, orgID, idpID, fn))
}

func (h hostIdentity) ChangingGroups(ctx context.Context, orgID uuid.UUID, fn func(ctx context.Context) error) error {
	return h.svc.ChangingGroups(ctx, orgID, fn)
}

func (h hostIdentity) CloseAccess(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason, source string) error {
	return sdkErr(h.svc.CloseAccess(ctx, tx, orgID, userID, reason, source))
}

func (h hostIdentity) Deprovision(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason, source string) error {
	return sdkErr(h.svc.Deprovision(ctx, tx, orgID, userID, reason, source))
}

func (h hostIdentity) Reactivate(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, source string) error {
	return sdkErr(h.svc.Reactivate(ctx, tx, orgID, userID, source))
}

func (h hostIdentity) RevokeSessions(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason string) error {
	return sdkErr(h.svc.RevokeSessions(ctx, tx, orgID, userID, reason))
}

func (h hostIdentity) Provision(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, in sdk.ProvisionInput) (uuid.UUID, bool, error) {
	id, created, err := h.svc.Provision(ctx, tx, orgID, in)
	return id, created, sdkErr(err)
}

func (h hostIdentity) QueueRoles(ctx context.Context, tx pgx.Tx, ref sdk.IdPRef, groups map[uuid.UUID][]string) ([]uuid.UUID, error) {
	return h.svc.QueueRoles(ctx, tx, ref, groups)
}

func (h hostIdentity) ApplyRoleMapping(ctx context.Context, tx pgx.Tx, ref sdk.IdPRef, userID uuid.UUID, groups []string) error {
	return sdkErr(h.svc.ApplyRoleMapping(ctx, tx, ref, userID, groups))
}

func (h hostIdentity) ApplyRoleMappings(ctx context.Context, tx pgx.Tx, ref sdk.IdPRef, groups map[uuid.UUID][]string) error {
	return sdkErr(h.svc.ApplyRoleMappings(ctx, tx, ref, groups))
}

func (h hostIdentity) CreateTeam(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, name string) (uuid.UUID, error) {
	id, err := h.svc.CreateTeamTx(ctx, tx, orgID, name)
	return id, sdkErr(err)
}

func (h hostIdentity) RenameTeam(ctx context.Context, tx pgx.Tx, orgID, teamID uuid.UUID, name string) error {
	return sdkErr(h.svc.RenameTeamTx(ctx, tx, orgID, teamID, name))
}

func (h hostIdentity) DeleteTeam(ctx context.Context, tx pgx.Tx, orgID, teamID uuid.UUID) error {
	return sdkErr(h.svc.DeleteTeamTx(ctx, tx, orgID, teamID))
}

func (h hostIdentity) SetTeamMember(ctx context.Context, tx pgx.Tx, orgID, teamID, userID uuid.UUID, member bool) error {
	return sdkErr(h.svc.SetTeamMemberTx(ctx, tx, orgID, teamID, userID, member))
}

func (h hostIdentity) SetTeamMembers(ctx context.Context, tx pgx.Tx, orgID, teamID uuid.UUID, userIDs []uuid.UUID, member bool) error {
	return sdkErr(h.svc.SetTeamMembersTx(ctx, tx, orgID, teamID, userIDs, member))
}

func (h hostIdentity) UserByVerifiedEmail(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, email string) (uuid.UUID, bool, error) {
	id, ok, err := h.svc.UserByVerifiedEmail(ctx, tx, orgID, email)
	return id, ok, sdkErr(err)
}

func (h hostIdentity) CreateUser(ctx context.Context, tx pgx.Tx, email, name, password string) (uuid.UUID, error) {
	id, err := h.svc.CreateUserTx(ctx, tx, email, name, password)
	return id, sdkErr(err)
}

func (h hostIdentity) AllowLetter(ctx context.Context, address string) (bool, error) {
	return h.svc.AllowLetter(ctx, address)
}

func (h hostIdentity) CreateOrganization(ctx context.Context, tx pgx.Tx, name string, ownerUserID uuid.UUID) (uuid.UUID, error) {
	if ownerUserID == uuid.Nil {
		return uuid.Nil, fmt.Errorf("an owner is required: %w", sdk.ErrInvalidArgument)
	}
	id, err := h.svc.CreateOrganization(ctx, tx, name, ownerUserID)
	return id, sdkErr(err)
}

func (h hostIdentity) LearnOwnerPlans(ctx context.Context, orgID uuid.UUID) error {
	return h.svc.LearnOwnerPlans(ctx, orgID)
}

func (h hostIdentity) KeepsOwnerSignIn(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, lost []sdk.Feature) error {
	return sdkErr(h.svc.KeepsOwnerSignIn(ctx, tx, orgID, lost))
}

func (h hostIdentity) MailOwners(ctx context.Context, tx pgx.Tx, ml sdk.Mail, lost []sdk.Feature, linkOnly bool) (int, error) {
	if _, ok := h.mod.MailTemplates[ml.Template]; !ok || len(ml.To) > 0 || len(ml.ToRoles) > 0 {
		return 0, fmt.Errorf("a mail to the owners takes a template of the module and no recipients, not %q: %w", ml.Template, sdk.ErrInvalidArgument)
	}
	links, err := h.svc.MailOwners(ctx, tx, ml.OrgID, h.mod.Name+"."+ml.Template, ml.Data, lost, linkOnly)
	return links, sdkErr(err)
}
