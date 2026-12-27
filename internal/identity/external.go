package identity

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// External login types are the ones modules use (sdk).
type (
	// IdPRef is the identity provider of an external login.
	IdPRef = sdk.IdPRef //nolint:revive // name fixed by contract
	// ExternalIdentity is a user an identity provider vouched for.
	ExternalIdentity = sdk.ExternalIdentity
	// ClaimMapping gives a team or a role to users whose claim matches.
	ClaimMapping = sdk.ClaimMapping
)

// ErrNoAccount answers an IdP login that matches no member and may not create one.
var ErrNoAccount = fmt.Errorf("no linked account: %w", apperr.ErrPermissionDenied)

// ExternalLogin opens a session for the user id that ref vouched for: the
// user ref.Lookup finds for the subject; else the member with the verified
// email; else, with AllowSignup and a verified email, a new member without a
// password. Otherwise it is ErrNoAccount, also when ref.Link refuses the
// link as a duplicate, for a temporary member (lockProviderLogin),
// or for a new member ErrDomainNotVerified (requireDomain), the refusal of an organization that
// is not active or a limits.LimitError when the plan has no place left. A
// disabled member is ErrMembershipDisabled before anything is written. In an
// organization that is not active the mapping of ref only takes away (syncMapping).
// ref.Link, the mapping of ref, the session and
// auth.login {method: ref.Kind, idp_id[, role]} share one transaction. A
// form login (ref.Password) of a user with a second factor commits the link
// and the mapping with an mfa_token instead of the session: CompleteMFA opens
// the session and writes auth.login. A redirect login asks no Werbot second
// factor (owner decision O1). A person makes ExternalPerUser sign-ins a minute through the
// providers of one organization. ref.Link can run again in a new transaction (signIn).
func (s *Service) ExternalLogin(ctx context.Context, ref IdPRef, id ExternalIdentity, userAgent string) (LoginResult, error) {
	userID, ok, err := ref.Lookup(ctx, id.Subject)
	if err != nil {
		return LoginResult{}, err
	}
	var (
		res LoginResult
		f   dbq.GetLoginFactorsRow
	)
	who, err := s.admitExternal(ctx, ref, userID, id)
	if err != nil {
		return LoginResult{}, err
	}
	org := s.signupLimits(ctx, ref, ok)
	err = s.signInExternal(ctx, ref.OrgID, who, func(ctx context.Context, tx pgx.Tx) (err error) {
		st := newStore(tx)
		if !ok {
			if userID, err = s.externalUser(ctx, tx, org, ref, id); err != nil {
				return err
			}
		}
		role, err := s.linkExternal(ctx, tx, ref, userID, id)
		if err != nil {
			return err
		}
		if ref.Password {
			c := tokenClaims{OrgID: &ref.OrgID, UserID: &userID, Role: role, LoginMethod: ref.Kind, IdPID: &ref.IdPID}
			if res.MFAToken, f, err = beginMFALogin(ctx, st, c); err != nil || res.MFAToken != "" {
				return err
			}
		}
		res.Token, err = s.externalSession(ctx, tx, ref, userID, role, userAgent)
		return err
	})
	if err != nil || res.MFAToken == "" {
		return res, s.externalRefused(ctx, ref, id, err)
	}
	return s.offerFactors(ctx, res, ref.OrgID, userID, f)
}

// signupLimits are the limits for a new member through ref. A login that signs
// nobody up, such as one of a linked user, needs none and waits for no plan.
func (s *Service) signupLimits(ctx context.Context, ref IdPRef, linked bool) limits.Org {
	if linked || !ref.AllowSignup {
		return limits.Org{}
	}
	return s.cfg.PlanLimits.For(ctx, ref.OrgID)
}

// linkExternal links userID to the subject of id through ref.Link in tx and
// syncs the mapping of ref; it returns the role the mapping gave, if any. A
// disabled member is refused before anything is written. The user and the
// membership are locked and the email verified before the link: the link, the
// mapping and the session refer to them (lock order: queue.go).
func (s *Service) linkExternal(ctx context.Context, tx pgx.Tx, ref IdPRef, userID uuid.UUID, id ExternalIdentity) (string, error) {
	st := newStore(tx)
	if err := lockForMapping(ctx, st, ref, userID); err != nil {
		return "", err
	}
	if err := lockProviderLogin(ctx, st, ref.OrgID, userID); err != nil {
		return "", err
	}
	if err := verifyExternalEmail(ctx, tx, ref.OrgID, userID, id); err != nil {
		return "", err
	}
	if err := ref.Link(ctx, tx, userID, id.Subject); isUniqueViolation(err) { // linked to another subject of the IdP
		return "", ErrNoAccount
	} else if err != nil {
		return "", err
	}
	diff, err := s.syncMapping(ctx, tx, ref.OrgID, userID, ref.Mapping, mappingClaims(id))
	return diff.Role, err
}

// lockProviderLogin is lockLoginMember for a session the identity provider of orgID
// opens. It does not speak for the account of a temporary member: ErrNoAccount.
func lockProviderLogin(ctx context.Context, st *dbq.Queries, orgID, userID uuid.UUID) error {
	m, err := lockLoginMember(ctx, st, orgID, userID, uuid.Nil)
	if err == nil && m.Support {
		err = ErrNoAccount
	}
	return err
}

// verifyExternalEmail marks the email of userID verified when the identity
// provider of orgID vouched for that email and the organization is trusted
// with it; otherwise the login goes on without the mark. It runs after the
// user lock, so an organization created while the login waited counts.
func verifyExternalEmail(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, id ExternalIdentity) error {
	if !id.EmailVerified {
		return nil
	}
	email := normalizeEmail(id.Email)
	t, err := trustEmail(ctx, newStore(tx), orgID, email)
	if err != nil || !t.mayVerify() {
		return err
	}
	return markEmailVerified(ctx, tx, userID, email)
}

// externalSession opens the session of userID in tx and writes auth.login
// {method: ref.Kind, idp_id[, role]}; role is the role the mapping gave.
func (s *Service) externalSession(ctx context.Context, tx pgx.Tx, ref IdPRef, userID uuid.UUID, role, userAgent string) (string, error) {
	token, err := s.createSession(ctx, newStore(tx), userID, ref.OrgID, true, userAgent)
	if err != nil {
		return "", err
	}
	data := map[string]any{"method": ref.Kind, "idp_id": ref.IdPID}
	if role != "" {
		data["role"] = role
	}
	return token, writeLoginAudit(ctx, tx, ref.OrgID, userID, data)
}

// externalUser finds or provisions the member of id, which ref links to no
// user; org has the limits for a new one, who passes requireDomain first. A
// member found by the email is locked (GetMemberByEmail).
func (s *Service) externalUser(ctx context.Context, tx pgx.Tx, org limits.Org, ref IdPRef, id ExternalIdentity) (uuid.UUID, error) {
	if !id.EmailVerified || id.Email == "" { // an unverified email never links nor signs up
		return uuid.Nil, ErrNoAccount
	}
	email := normalizeEmail(id.Email)
	userID, err := newStore(tx).GetMemberByEmail(ctx, dbq.GetMemberByEmailParams{OrgID: ref.OrgID, Email: email})
	if !errors.Is(err, pgx.ErrNoRows) {
		return userID, err
	}
	if !ref.AllowSignup {
		return uuid.Nil, ErrNoAccount
	}
	if err := s.requireDomain(ctx, newStore(tx), ref.OrgID, email); err != nil {
		return uuid.Nil, err
	}
	return s.signupUser(ctx, tx, org, ref.OrgID, id.Name, email)
}

// signupUser creates a member without a password (owner decision O2). An email
// that may not sign up (checkSignup) is ErrNoAccount also when the plan has no
// place left or orgID is not active: only who would get an account hears of it.
func (s *Service) signupUser(ctx context.Context, tx pgx.Tx, org limits.Org, orgID uuid.UUID, name, email string) (uuid.UUID, error) {
	st := newStore(tx)
	if err := checkSignup(ctx, st, orgID, email); err != nil {
		return uuid.Nil, err
	}
	if err := orgstate.RequireActive(ctx, tx, orgID); err != nil {
		return uuid.Nil, err
	}
	if err := org.Check(ctx, tx, sdk.LimitActiveHumans); err != nil {
		return uuid.Nil, err
	}
	login, err := uniqueLogin(ctx, st, signupLogin(email))
	if err != nil {
		return uuid.Nil, err
	}
	id, err := st.CreateUser(ctx, dbq.CreateUserParams{Email: email, Login: login, Name: s.providerName(name, login)})
	if isUniqueViolation(err) { // somebody took the email meanwhile
		return uuid.Nil, ErrNoAccount
	}
	if err != nil {
		return uuid.Nil, err
	}
	return id, st.CreateMembership(ctx, dbq.CreateMembershipParams{OrgID: orgID, UserID: id, Role: principal.RoleMember})
}

// checkSignup refuses with ErrNoAccount an email whose domain another
// organization verified and one of a user outside orgID.
func checkSignup(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, email string) error {
	t, err := trustEmail(ctx, st, orgID, email)
	if err != nil {
		return err
	}
	if !t.mayCreate() {
		return ErrNoAccount
	}
	if _, err = st.UserIDByEmail(ctx, email); errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return cmp.Or(err, ErrNoAccount)
}

// SetSessionCookie sets the session cookie of token on w.
func (s *Service) SetSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, newSessionCookie(token, sessionMaxAge, s.cfg.SecureCookies))
}

// RevokeUserSessions signs userID, whom the identity provider of orgID refuses,
// out of orgID (signOutTx). Without the membership nothing is left to end. When the
// database is busy it tries again (dbx.Again) and then returns ErrNotSignedOut.
func (s *Service) RevokeUserSessions(ctx context.Context, orgID, userID uuid.UUID, reason string) error {
	return dbx.Again(ctx, ErrNotSignedOut, func(ctx context.Context, fn func(pgx.Tx) error) error {
		return s.changeMembers(ctx, orgID, userID, fn)
	}, func(ctx context.Context, tx pgx.Tx) error {
		tx, err := dbx.EndingSupport(ctx, tx, orgID, userID)
		if err != nil {
			return err
		}
		_, err = lockMember(ctx, newStore(tx), orgID, userID)
		if errors.Is(err, errNoMember) {
			return nil
		}
		if err == nil {
			_, err = s.signOutTx(ctx, tx, orgID, userID, reason)
		}
		return err
	})
}

// signOutTx is revokeUserSessionsTx that also ends the support access of userID to
// other organizations (RecordSignOut). The caller holds the membership (lockMember).
func (s *Service) signOutTx(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason string) (int64, error) {
	if err := newStore(tx).RecordSignOut(ctx, dbq.RecordSignOutParams{OrgID: orgID, UserID: userID}); err != nil {
		return 0, err
	}
	return s.revokeUserSessionsTx(ctx, tx, orgID, userID, reason)
}

// revokeUserSessionsTx is revokeSessions that also ends the agent runs of the
// revoked CLI sessions; n counts the sessions it ended.
func (s *Service) revokeUserSessionsTx(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason string) (int64, error) {
	n, cli, err := revokeSessions(ctx, newStore(tx), orgID, userID, reason)
	if err != nil {
		return 0, err
	}
	return n, s.endSessionRuns(ctx, tx, cli, reason)
}

// revokeSessions ends the cookie sessions of userID in orgID, with the CLI
// codes they approved (approved_session), the logins that wait for their
// second factor there and the email change links asked for there, and revokes the CLI sessions with reason, leaving their
// agent runs to the caller; n counts the cookie and CLI sessions, cli are the
// revoked CLI sessions. The CLI sessions come last: an exchange under way holds
// its code, so its session is there when they are looked up. The caller holds
// the membership (lockMember), for which every sign-in waits.
func revokeSessions(ctx context.Context, st *dbq.Queries, orgID, userID uuid.UUID, reason string) (n int64, cli []uuid.UUID, err error) {
	if n, err = st.DeleteOrgUserSessions(ctx, dbq.DeleteOrgUserSessionsParams{OrgID: orgID, UserID: userID}); err != nil {
		return 0, nil, err
	}
	if err = st.VoidUserTokens(ctx, dbq.VoidUserTokensParams{UserID: userID, Kind: tokenMFALogin, OrgID: &orgID}); err != nil {
		return 0, nil, err
	}
	if err = st.VoidUserTokens(ctx, dbq.VoidUserTokensParams{UserID: userID, Kind: tokenEmailChange, OrgID: &orgID}); err != nil {
		return 0, nil, err
	}
	cli, err = st.RevokeOrgUserCLISessions(ctx, dbq.RevokeOrgUserCLISessionsParams{Reason: reason, OrgID: orgID, UserID: userID})
	if err != nil {
		return 0, nil, err
	}
	return n + int64(len(cli)), cli, nil
}
