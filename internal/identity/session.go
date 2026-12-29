package identity

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/domainname"
	"github.com/werbot/werbot/internal/platform/principal"
)

const (
	sessionMaxAge = 7 * 24 * 60 * 60 // seconds; the SQL side uses interval '7 days'
	maxUserAgent  = 512              // bytes stored in user_session.user_agent
	retryAfter    = "5"              // seconds, when a credential cannot be looked up now
)

// createSession stores a new session for userID in orgID and returns its
// token; a membership that is disabled, expired or missing is ErrMembershipDisabled.
// Every cookie session opens here. viaIDP: the identity provider of orgID
// vouched for the user, who is locked by tx of st; the session may then be
// bound to orgID (CreateSession).
func (s *Service) createSession(ctx context.Context, st *dbq.Queries, userID, orgID uuid.UUID, viaIDP bool, userAgent string) (string, error) {
	raw, hash := newSecret()
	var domain *string
	if viaIDP {
		u, err := st.GetProfile(ctx, userID)
		if err != nil {
			return "", err
		}
		domain = new(domainname.OfEmail(u.Email))
	}
	var ip *netip.Addr
	if a := clientip.From(ctx); a.IsValid() {
		ip = &a
	}
	if len(userAgent) > maxUserAgent {
		userAgent = userAgent[:maxUserAgent]
	}
	n, err := st.CreateSession(ctx, dbq.CreateSessionParams{
		TokenHash: hash, UserID: userID, OrgID: orgID, Ip: ip,
		UserAgent: strings.ToValidUTF8(userAgent, ""), // the cut or the client may leave invalid UTF-8
		IdpDomain: domain,
	})
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", ErrMembershipDisabled
	}
	return raw, nil
}

// AuthenticateSession resolves a session token to its principal; an unknown
// or expired token, or a removed, disabled or expired membership, gives ErrUnauthenticated.
func (s *Service) AuthenticateSession(ctx context.Context, rawToken string) (principal.Principal, error) {
	p, _, _, err := s.authenticate(ctx, rawToken)
	return p, err
}

// authenticate is AuthenticateSession that also returns the caller's MFA
// state and reports whether the session was extended (last seen over a
// minute ago), so the cookie is set again.
func (s *Service) authenticate(ctx context.Context, rawToken string) (p principal.Principal, mfa mfaState, extended bool, err error) {
	err = dbx.System(ctx, s.pool, dbx.ReasonSession, func(tx pgx.Tx) error {
		st := newStore(tx)
		row, err := st.GetSessionByToken(ctx, hashSecret(rawToken))
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.ErrUnauthenticated
		}
		if err != nil {
			return err
		}
		p = principal.Principal{UserID: row.UserID, OrgID: row.OrgID, Role: row.Role, SessionID: row.ID, AuthMethod: principal.AuthMethodCookie,
			MFAAt: row.MfaAt, InstanceAdmin: row.InstanceAdmin, IdPBound: row.IdpBound, OrgState: row.OrgState,
			SupportRequestID: row.SupportRequestID}
		mfa = mfaState{RequireMFA: row.RequireMfa, HasFactor: row.HasFactor, FreshAt: row.MfaAt}
		if !row.Stale {
			return nil
		}
		extended = true
		return st.ExtendSession(ctx, dbq.ExtendSessionParams{ID: row.ID, OrgID: row.OrgID})
	})
	if err != nil {
		return principal.Principal{}, mfaState{}, false, err
	}
	return p, mfa, extended, nil
}

// CurrentSession returns the caller's user, organization and role, and the support
// accesses to the organization, which every member may know.
func (s *Service) CurrentSession(ctx context.Context) (SessionInfo, error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return SessionInfo{}, err
	}
	var info SessionInfo
	err = dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		r, err := newStore(tx).GetSessionInfo(ctx, dbq.GetSessionInfoParams{OrgID: p.OrgID, UserID: p.UserID})
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.ErrUnauthenticated
		}
		if err != nil {
			return err
		}
		info = SessionInfo{
			User:  User{ID: r.ID, Email: r.Email, Login: r.Login, Name: r.Name, CreatedAt: r.CreatedAt},
			OrgID: p.OrgID, OrgName: r.OrgName, Role: r.Role, OrgState: r.OrgState, PurgeAfter: r.PurgeAfter, ParentID: r.ParentID,
		}
		if s.supportAccess != nil {
			info.Support, err = s.supportAccess(ctx, tx, p.OrgID)
		}
		return err
	})
	return info, err
}

// Middleware puts the principal of a valid session cookie or, when bearer is
// set, of a CLI access token (Authorization: Bearer) into the request
// context, with the caller's MFA state; a caller who must enroll a second
// factor first is refused on /api/ and SSH relay paths (mfaGate). With an Authorization
// header the cookie is never read, even when the token is bad. A missing or
// invalid credential is not an error: the request goes on without a subject
// and handlers decide with principal.Require. A failed lookup (database
// down, pool timeout) is logged and answers Connect calls with Unavailable
// and the paths of signedInPath with 503, both with Retry-After, so clients retry instead of
// going to the login page or, on a run of an agent, ending for good on 401;
// other paths (the SPA, the IdP logins) are served without a subject.
func Middleware(s *Service, bearer BearerVerifier) func(http.Handler) http.Handler {
	logger := s.logger()
	errw := connect.NewErrorWriter()
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, mfa, found, err := s.credential(w.Header(), r, bearer)
			switch {
			case !found:
			case err == nil:
				r = r.WithContext(withMFAState(principal.With(r.Context(), p), mfa))
				if !mfaGate(w, r) {
					return
				}
			case r.Context().Err() != nil: // client went away: not a store failure
				return
			case !errors.Is(err, apperr.ErrUnauthenticated):
				logger.Warn("session lookup failed", "err", err) // no path: SPA paths carry one-time tokens
				if refuseUnavailable(w, r, errw) {
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// refuseUnavailable answers a failed credential lookup on the paths that need a
// credential: Connect calls and those of signedInPath. It reports whether it answered.
func refuseUnavailable(w http.ResponseWriter, r *http.Request, errw *connect.ErrorWriter) bool {
	switch path := r.URL.Path; {
	case strings.HasPrefix(path, "/werbot."):
		w.Header().Set("Retry-After", retryAfter)
		_ = errw.Write(w, r, apperr.ToConnect(apperr.ErrUnavailable))
	case signedInPath(path):
		w.Header().Set("Retry-After", retryAfter)
		http.Error(w, "try again later", http.StatusServiceUnavailable)
	default:
		return false
	}
	return true
}

// credential resolves the request's Bearer token or, without an
// Authorization header, its session cookie, set again in the headers answer when the
// session was extended; found is false when the request carries neither.
func (s *Service) credential(answer http.Header, r *http.Request, bearer BearerVerifier) (p principal.Principal, mfa mfaState, found bool, err error) {
	if authz := r.Header.Get("Authorization"); bearer != nil && authz != "" {
		p, mfa, err = s.authenticateBearer(r.Context(), bearer, authz)
		return p, mfa, true, err
	}
	secure := s.cfg.SecureCookies
	c, cerr := r.Cookie(sessionCookieName(secure))
	if cerr != nil {
		return p, mfa, false, nil
	}
	p, mfa, extended, err := s.authenticate(r.Context(), c.Value)
	if err == nil && extended {
		answer.Add("Set-Cookie", newSessionCookie(c.Value, sessionMaxAge, secure).String())
	}
	return p, mfa, true, err
}

// sessionCookieName: "__Host-" requires Secure, so development (plain http) drops the prefix.
func sessionCookieName(secure bool) string {
	if secure {
		return "__Host-werbot_session"
	}
	return "werbot_session"
}

// newSessionCookie builds the session cookie; maxAge < 0 deletes it.
func newSessionCookie(token string, maxAge int, secure bool) *http.Cookie {
	return &http.Cookie{ //nolint:gosec // Secure is false only for WERBOT_ENV=development (plain http)
		Name: sessionCookieName(secure), Value: token, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode,
	}
}
