package identity

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/rate"
	"github.com/werbot/werbot/sdk"
)

// MFATokenTTL is how long the mfa_token of a password login can be finished
// with CompleteMFA.
const MFATokenTTL = 5 * time.Minute

// LoginResult answers Login and ExternalLogin.
type LoginResult = sdk.LoginResult

// MFAProof is the second factor of CompleteMFA: exactly one field is set.
type MFAProof struct {
	TOTP, RecoveryCode string
	Assertion          []byte // the browser's WebAuthn assertion (JSON)
}

// method names the factor of the proof; anything but exactly one is ErrInvalidArgument.
func (p MFAProof) method() (string, error) {
	var set []string
	if p.TOTP != "" {
		set = append(set, factorTOTP)
	}
	if p.RecoveryCode != "" {
		set = append(set, factorRecovery)
	}
	if len(p.Assertion) > 0 {
		set = append(set, factorWebAuthn)
	}
	if len(set) != 1 {
		return "", fmt.Errorf("exactly one second factor is required: %w", apperr.ErrInvalidArgument)
	}
	return set[0], nil
}

// finishLogin opens the session of a user who passed the password check
// with the credentials was and has no second factor, or issues the mfa_token
// and offers the factors. auth.login is written only when a session is opened.
// Login read the user in an earlier transaction: a user with another password
// or email by now, or a member who must use the identity provider, is
// errInvalidCredentials, as when Login finds it out itself.
func (s *Service) finishLogin(ctx context.Context, userID, orgID uuid.UUID, was credentials, userAgent string) (LoginResult, error) {
	var (
		res LoginResult
		f   dbq.GetLoginFactorsRow
	)
	err := s.signIn(ctx, userID, orgstate.ShareAccount, func(ctx context.Context, tx pgx.Tx) (err error) {
		res, f, err = s.passwordSession(ctx, tx, userID, orgID, was, userAgent)
		return err
	})
	if errors.Is(err, ErrSSORequired) {
		return LoginResult{}, errInvalidCredentials
	}
	if err != nil || res.Token != "" {
		return res, err
	}
	return s.offerFactors(ctx, res, orgID, userID, f)
}

// passwordSession is finishLogin's effect in tx: the session, or the mfa_token
// of a user with the second factors f.
func (s *Service) passwordSession(ctx context.Context, tx pgx.Tx, userID, orgID uuid.UUID, was credentials, userAgent string) (res LoginResult, f dbq.GetLoginFactorsRow, err error) {
	st := newStore(tx)
	if err = lockPasswordLogin(ctx, st, orgID, userID); err != nil {
		return res, f, err
	}
	if err = recheckPassword(ctx, st, userID, was, errInvalidCredentials); err != nil {
		return res, f, err
	}
	if res.MFAToken, f, err = beginMFALogin(ctx, st, tokenClaims{OrgID: &orgID, UserID: &userID}); err != nil || res.MFAToken != "" {
		return res, f, err
	}
	if res.Token, err = s.createSession(ctx, st, userID, orgID, false, userAgent); err != nil {
		return res, f, err
	}
	return res, f, writeLoginAudit(ctx, tx, orgID, userID, map[string]any{"method": "password"})
}

// beginMFALogin issues the mfa_token of c's user when the user has a second
// factor (TOTP or passkey), and returns the factors offerFactors lists after
// the commit; the token is empty when the user has none.
func beginMFALogin(ctx context.Context, st *dbq.Queries, c tokenClaims) (string, dbq.GetLoginFactorsRow, error) {
	f, err := st.GetLoginFactors(ctx, *c.UserID)
	if err != nil || (!f.HasTotp && !f.HasPasskey) {
		return "", f, err
	}
	token, err := issueToken(ctx, st, tokenMFALogin, c)
	return token, f, err
}

// offerFactors lists the factors res.MFAToken can be finished with and starts
// the WebAuthn login ceremony bound to the token when passkeys are on.
func (s *Service) offerFactors(ctx context.Context, res LoginResult, orgID, userID uuid.UUID, f dbq.GetLoginFactorsRow) (LoginResult, error) {
	if f.HasPasskey && s.wa != nil {
		opts, err := s.BeginWebAuthnLogin(ctx, orgID, userID, "login", mfaRef(res.MFAToken), MFATokenTTL)
		if err != nil {
			return LoginResult{}, err
		}
		res.Methods, res.WebAuthnOptions = append(res.Methods, factorWebAuthn), opts
	}
	if f.HasTotp {
		res.Methods = append(res.Methods, factorTOTP)
	}
	if f.HasRecovery {
		res.Methods = append(res.Methods, factorRecovery)
	}
	return res, nil
}

// mfaRef binds the WebAuthn login ceremony to its mfa_token by the token's hash.
func mfaRef(mfaToken string) string { return hex.EncodeToString(hashSecret(mfaToken)) }

// CompleteMFA finishes a password login or a form external login: it spends
// mfaToken and opens a session that has passed a second factor (mfa_at =
// now()); auth.login names the token's login method and IdP. An unknown, used
// or expired token is ErrNotFound, also one issued before a new password
// or email (endOtherSignIns) or a revoke (revokeSessions). A TOTP or recovery
// code attempt counts against mfa:<user_id> first (WebAuthn does not), unless it ends
// as orgstate.ErrSignInBusy. A wrong factor is ErrInvalidCode: the token stays usable and auth.mfa.fail is written.
// The token of a password login is ErrSSORequired when the organization turned
// sso_enforced on since, or the owner lost the role; that of an external login
// ErrNoAccount when the user is only a temporary member by now.
func (s *Service) CompleteMFA(ctx context.Context, mfaToken string, proof MFAProof, userAgent string) (string, error) {
	method, err := proof.method()
	if err != nil {
		return "", err
	}
	var who dbq.GetMFALoginTokenRow
	err = dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		who, err = newStore(tx).GetMFALoginToken(ctx, hashSecret(mfaToken))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errInvalidToken
	}
	if err != nil {
		return "", err
	}
	if method != factorWebAuthn {
		if err := s.limit(ctx, "mfa:"+who.UserID.String(), MFAAttempts, MFAWindow); err != nil {
			return "", err
		}
	}
	var token string
	err = s.signIn(ctx, who.UserID, orgstate.ChangeAccount, func(ctx context.Context, tx pgx.Tx) (err error) {
		token, err = s.mfaSession(ctx, tx, who, mfaToken, proof, method, userAgent)
		return err
	})
	if err != nil {
		return "", s.mfaRefused(ctx, who, method, err)
	}
	return token, nil
}

// mfaRefused is err of CompleteMFA after what goes with it: a wrong factor or a locked passkey
// is audited; an attempt that ended as busy has tried no factor in vain and is given back.
func (s *Service) mfaRefused(ctx context.Context, who dbq.GetMFALoginTokenRow, method string, err error) error {
	switch {
	case errors.Is(err, orgstate.ErrSignInBusy) && method != factorWebAuthn:
		if gerr := rate.Undo(ctx, s.pool, "mfa:"+who.UserID.String()); gerr != nil {
			s.logger().WarnContext(ctx, "a busy sign-in has cost an attempt at the second factor", "err", gerr)
		}
	case errors.Is(err, apperr.ErrPermissionDenied) && !errors.Is(err, ErrMembershipDisabled) && !errors.Is(err, ErrNoAccount):
		return errors.Join(err, s.auditMFAFail(ctx, who.OrgID, who.UserID, method))
	}
	return err
}

// lockMFALogin locks the user, as consumeToken does, then the membership of the
// login that mfaToken finishes: before the token, which a revoke reaches in
// that order. A token that ended before the user was locked is errInvalidToken.
func lockMFALogin(ctx context.Context, st *dbq.Queries, who dbq.GetMFALoginTokenRow, mfaToken string) error {
	if err := st.LockUser(ctx, who.UserID); err != nil {
		return err
	}
	if _, err := tokenUser(ctx, st, tokenMFALogin, mfaToken); err != nil {
		return err
	}
	if who.LoginMethod == nil {
		return lockPasswordLogin(ctx, st, who.OrgID, who.UserID)
	}
	return lockProviderLogin(ctx, st, who.OrgID, who.UserID)
}

// mfaSession is CompleteMFA's effect in tx: it locks the user and the
// membership, spends the token, checks the factor of the token's user and opens
// the session; a passkey or TOTP check is recorded as mfa_verification of the
// session (web:<id>).
func (s *Service) mfaSession(ctx context.Context, tx pgx.Tx, who dbq.GetMFALoginTokenRow, mfaToken string, proof MFAProof, method, userAgent string) (string, error) {
	st := newStore(tx)
	if err := lockMFALogin(ctx, st, who, mfaToken); err != nil {
		return "", err
	}
	claims, err := spendToken(ctx, st, tokenMFALogin, mfaToken)
	if err != nil {
		return "", err
	}
	if err = s.checkProof(ctx, tx, who, mfaRef(mfaToken), proof, method); err != nil {
		return "", err
	}
	token, err := s.createSession(ctx, st, who.UserID, who.OrgID, who.LoginMethod != nil, userAgent)
	if err != nil {
		return "", err
	}
	sid, err := st.SetSessionMFA(ctx, hashSecret(token))
	if err != nil {
		return "", err
	}
	if method != factorRecovery {
		err := st.CreateMFAVerification(ctx, dbq.CreateMFAVerificationParams{OrgID: who.OrgID, UserID: who.UserID, Binding: "web:" + sid.String(), Method: method})
		if err != nil {
			return "", err
		}
	}
	return token, writeLoginAudit(ctx, tx, who.OrgID, who.UserID, mfaLoginData(who, claims.Role, method))
}

// checkProof spends the factor of method in tx.
func (s *Service) checkProof(ctx context.Context, tx pgx.Tx, who dbq.GetMFALoginTokenRow, ref string, proof MFAProof, method string) error {
	switch method {
	case factorTOTP:
		return s.checkTOTP(ctx, tx, who.UserID, proof.TOTP)
	case factorRecovery:
		return s.useRecoveryCode(ctx, tx, who.UserID, proof.RecoveryCode)
	}
	_, err := s.FinishWebAuthnLogin(ctx, tx, who.OrgID, who.UserID, "login", ref, proof.Assertion)
	return err
}

// mfaLoginData is the auth.login data of a login finished with the factor
// mfa ("totp", "webauthn" or "recovery"): the token's login method and IdP,
// "password" and none for a password login, and role, the role the mapping
// of a form login gave, when set.
func mfaLoginData(who dbq.GetMFALoginTokenRow, role, mfa string) map[string]any {
	data := map[string]any{"method": "password", "mfa": mfa}
	if role != "" {
		data["role"] = role
	}
	if who.LoginMethod != nil {
		data["method"] = *who.LoginMethod
	}
	if who.IdpID != nil {
		data["idp_id"] = *who.IdpID
	}
	return data
}

// writeLoginAudit records auth.login of userID with data.
func writeLoginAudit(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, data map[string]any) error {
	return auditlog.Write(ctx, tx, auditlog.Event{
		OrgID: &orgID, ActorUserID: &userID, ActorKind: "user", Action: "auth.login", IP: clientip.From(ctx), Data: data,
	})
}
