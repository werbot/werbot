package identity

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/sdk"
)

// provisionLockWait is how long the transaction of Provision waits for each lock once it has the
// account of an existing user, for which the sign-ins to other organizations wait.
const provisionLockWait = "500ms"

// ProvisionInput is a user an identity provider provisions (sdk).
type ProvisionInput = sdk.ProvisionInput

// Provision returns the user with in.Email and makes it a member of orgID in
// the caller's tx; an existing membership keeps its role and state. A user
// the organization may not link, also one with a password who never proved the
// address, or an account it may not create (emailTrust), is ErrAlreadyExists
// before anything is written; so are ErrDomainNotVerified for everybody but a member
// (requireDomain), the refusal of an organization that is not
// active (requireJoinable) and a limits.LimitError, when the plan has no place
// left for a new member. The plan is the one cached when the module asked
// for the grant of orgID, before it opened tx: one that is not cached is asked
// for while tx holds a connection. A new user (created) has no password, as an IdP
// signup: its login comes from in.LoginHint, else from the email; its name is
// in.Name (providerName), else the email. The caller audits.
func (s *Service) Provision(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, in ProvisionInput) (userID uuid.UUID, created bool, err error) {
	email := normalizeEmail(in.Email)
	if at := strings.LastIndexByte(email, '@'); at < 1 || at == len(email)-1 || len(email) > 254 {
		return uuid.Nil, false, fmt.Errorf("a valid email is required: %w", apperr.ErrInvalidArgument)
	}
	org := s.cfg.PlanLimits.For(ctx, orgID)
	st := newStore(tx)
	userID, created, err = s.provisionTarget(ctx, st, orgID, email)
	if err == nil {
		err = requireJoinable(ctx, tx, orgID, userID)
	}
	if err == nil {
		err = checkJoin(ctx, tx, org, orgID, userID)
	}
	if err == nil && created {
		userID, err = s.createProvisioned(ctx, st, email, in)
	}
	if err != nil {
		return uuid.Nil, false, err
	}
	return userID, created, st.JoinOrg(ctx, dbq.JoinOrgParams{OrgID: orgID, UserID: userID})
}

// requireJoinable refuses userID (uuid.Nil: a user not created yet) as a new
// member of an organization that is not active (orgstate.RequireActive). A member
// passes: nothing is joined, and an identity provider that creates the user again
// to disable them must get that far.
func requireJoinable(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID) error {
	refused := orgstate.RequireActive(ctx, tx, orgID)
	if !errors.Is(refused, apperr.ErrFailedPrecondition) {
		return refused
	}
	_, err := newStore(tx).GetMemberRole(ctx, dbq.GetMemberRoleParams{OrgID: orgID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return refused
	}
	return err
}

// provisionTarget finds the user with email that orgID may make its member;
// create: nobody has the email and orgID may create the account. The user
// stays locked, so two organizations cannot both take over a user without one,
// and the email cannot move to another account after the check. An email outside the
// verified domains is for a member only: who is none is refused before the account is
// locked, for which others may wait, and who is none any more under the lock.
func (s *Service) provisionTarget(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, email string) (userID uuid.UUID, create bool, err error) {
	outside := s.requireDomain(ctx, st, orgID, email)
	if err := passMember(ctx, st, orgID, email, outside); err != nil {
		return uuid.Nil, false, err
	}
	userID, err = st.LockUserByEmail(ctx, email)
	create = errors.Is(err, pgx.ErrNoRows)
	if err != nil && !create {
		return uuid.Nil, false, err
	}
	if !create {
		if _, err := st.SwapLockWait(ctx, provisionLockWait); err != nil {
			return uuid.Nil, false, err
		}
	}
	t, err := trustEmail(ctx, st, orgID, email)
	if err != nil {
		return uuid.Nil, false, err
	}
	if err := t.refusal(create, outside); err != nil {
		return uuid.Nil, false, err
	}
	return userID, create, nil
}

// refusal is why the organization may not have the person as its member, nil when it may.
// create: nobody has the email; outside: the answer of requireDomain.
func (t emailTrust) refusal(create bool, outside error) error {
	switch {
	case outside != nil && !t.Member:
		return outside
	case create && !t.mayCreate(), !create && !t.mayLink():
		return fmt.Errorf("email already in use: %w", apperr.ErrAlreadyExists)
	}
	return nil
}

// passMember is outside, the answer of requireDomain, unless it is ErrDomainNotVerified and
// email belongs to a member of orgID.
func passMember(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, email string, outside error) error {
	if !errors.Is(outside, ErrDomainNotVerified) {
		return outside
	}
	_, err := st.FindMemberByEmail(ctx, dbq.FindMemberByEmailParams{OrgID: orgID, Email: email})
	if errors.Is(err, pgx.ErrNoRows) {
		return outside
	}
	return err
}

// createProvisioned creates the user email of in without a password.
func (s *Service) createProvisioned(ctx context.Context, st *dbq.Queries, email string, in ProvisionInput) (uuid.UUID, error) {
	login, err := uniqueLogin(ctx, st, signupLogin(cmp.Or(strings.TrimSpace(in.LoginHint), email)))
	if err != nil {
		return uuid.Nil, err
	}
	name := s.providerName(cmp.Or(strings.TrimSpace(in.Name), email), login)
	return st.CreateUser(ctx, dbq.CreateUserParams{Email: email, Login: login, Name: name})
}
