package session

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/nextpath"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session/dbq"
)

// App session limits: a login code lives AppCodeTTL, an app session ends
// after AppIdleTimeout without a request and lasts at most the resource's
// max_duration, else AppMaxDuration. The database clock checks them all.
const (
	AppCodeTTL     = 60 * time.Second
	AppIdleTimeout = time.Hour
	AppMaxDuration = 12 * time.Hour
)

// appTTLs override AppCodeTTL and AppIdleTimeout when set.
type appTTLs struct{ codeTTL, idle time.Duration }

// AppSession is a user's session with an application of a pool: from a
// browser session (UserSessionID) or an access token of a CLI session
// (CLISessionID, AgentRunID for an agent's run).
type AppSession struct {
	ID, OrgID, UserID, ResourceID, GatewayID uuid.UUID
	UserSessionID, CLISessionID, AgentRunID  *uuid.UUID
	ExpiresAt                                time.Time
}

// TokenSubject is the verified access token behind a Werbot-Token: its
// user, CLI session, agent run and expiry.
type TokenSubject struct {
	UserID       uuid.UUID
	CLISessionID uuid.UUID
	AgentRunID   *uuid.UUID
	Expiry       time.Time
}

// OpenAppInput is a request to open an application: Next is the path to
// land on, State the browser's login state (empty: start at the login page).
type OpenAppInput struct {
	ResourceID  uuid.UUID
	Next, State string
}

var (
	errNotApp       = fmt.Errorf("resource is not an application: %w", apperr.ErrInvalidArgument)
	errNoAppsDomain = fmt.Errorf("apps domain is not configured: %w", apperr.ErrFailedPrecondition)
	errAppState     = fmt.Errorf("invalid app login state: %w", apperr.ErrInvalidArgument)
	errAppBrowser   = fmt.Errorf("an app login code needs a browser session: %w", apperr.ErrPermissionDenied)
	errAppCode      = fmt.Errorf("app login code is not valid: %w", apperr.ErrPermissionDenied)
	errAppToken     = fmt.Errorf("access token cannot open this application: %w", apperr.ErrPermissionDenied)
	errNoAppSession = fmt.Errorf("app session not found: %w", apperr.ErrNotFound)
	errAppNotFound  = fmt.Errorf("resource not found: %w", apperr.ErrNotFound)
	stateRe         = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
)

// HeaderSSOCheck reports whether the application resourceID signs users in
// with an identity header that nothing lets it verify.
type HeaderSSOCheck func(ctx context.Context, orgID, resourceID uuid.UUID) (bool, error)

// SetHeaderSSOCheck makes OpenApp record on app.open what check reports. Call
// it before serving.
func (s *Service) SetHeaderSSOCheck(check HeaderSSOCheck) { s.headerSSO = check }

// openData is the data of app.open: the resource and, when true,
// header_sso_unverified.
func (s *Service) openData(ctx context.Context, orgID, resourceID uuid.UUID) (map[string]any, error) {
	data := map[string]any{"resource_id": resourceID.String()}
	if s.headerSSO == nil {
		return data, nil
	}
	unverified, err := s.headerSSO(ctx, orgID, resourceID)
	if unverified {
		data["header_sso_unverified"] = true
	}
	return data, err
}

// httpApp refuses a type without kind http.
func httpApp(typ string) error {
	if t, ok := connector.Lookup(typ); !ok || !slices.Contains(t.Kinds, connector.KindHTTP) {
		return errNotApp
	}
	return nil
}

// appOrigin is the origin and pool of an application whose type passes check;
// a resource of another organization is not found.
func appOrigin(ctx context.Context, q *dbq.Queries, orgID, resourceID uuid.UUID, check func(typ string) error) (string, uuid.UUID, error) {
	r, err := q.AppResource(ctx, dbq.AppResourceParams{ID: resourceID, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", uuid.Nil, errAppNotFound
	}
	if err != nil {
		return "", uuid.Nil, err
	}
	if err := check(r.Type); err != nil {
		return "", uuid.Nil, err
	}
	if r.GatewayID == nil || r.AppsDomain == "" {
		return "", uuid.Nil, errNoAppsDomain
	}
	return "https://" + r.Subdomain + "." + r.AppsDomain, *r.GatewayID, nil
}

// AppOrigin is the origin of the application resourceID of orgID,
// https://<slug>.<apps domain>.
func (s *Service) AppOrigin(ctx context.Context, orgID, resourceID uuid.UUID) (origin string, err error) {
	err = dbx.InOrg(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) (err error) {
		origin, _, err = appOrigin(ctx, dbq.New(tx), orgID, resourceID, httpApp)
		return err
	})
	return origin, err
}

// OpenApp is the URL that opens an application for p, whose access the
// caller checked. Without a state it is the application's login page; with
// one (43 chars base64url, a browser session only) it is the callback with a
// one-time login code bound to p's user and browser session, the resource,
// its pool and the state, audited as app.open. Next is a path of the
// application, else "/". A resource of TokenTypes has no login.
func (s *Service) OpenApp(ctx context.Context, p principal.Principal, in OpenAppInput) (string, error) {
	next := nextpath.Safe(in.Next)
	var data map[string]any // of app.open
	if in.State != "" {
		if !stateRe.MatchString(in.State) {
			return "", errAppState
		}
		if p.AuthMethod != principal.AuthMethodCookie || p.SessionID == uuid.Nil {
			return "", errAppBrowser
		}
		// read before the transaction: the check takes connections of its own
		var err error
		if data, err = s.openData(ctx, p.OrgID, in.ResourceID); err != nil {
			return "", err
		}
	}
	var link string
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		origin, gatewayID, err := appOrigin(ctx, q, p.OrgID, in.ResourceID, browserApp)
		if err != nil {
			return err
		}
		if in.State == "" {
			link = origin + "/.werbot/login?" + url.Values{"next": {next}}.Encode()
			return nil
		}
		code, err := s.issueAppCode(ctx, tx, p, in, gatewayID, data)
		link = origin + "/.werbot/callback?" + url.Values{"code": {code}, "next": {next}}.Encode()
		return err
	})
	return link, err
}

// issueAppCode stores the hash of a new login code of p for the resource in
// gatewayID and audits app.open with data; codes expired over an hour ago go.
func (s *Service) issueAppCode(ctx context.Context, tx pgx.Tx, p principal.Principal, in OpenAppInput, gatewayID uuid.UUID, data map[string]any) (string, error) {
	q := dbq.New(tx)
	if err := q.DeleteStaleAppLoginCodes(ctx, p.OrgID); err != nil {
		return "", err
	}
	code := randomToken()
	err := q.InsertAppLoginCode(ctx, dbq.InsertAppLoginCodeParams{
		CodeHash: hashOf(code), StateHash: hashOf(in.State), OrgID: p.OrgID, UserID: p.UserID, ResourceID: in.ResourceID,
		GatewayID: gatewayID, UserSessionID: p.SessionID, TtlSecs: cmp.Or(s.apps.codeTTL, AppCodeTTL).Seconds(),
	})
	if err != nil {
		return "", err
	}
	return code, auditAppOpen(ctx, tx, p, in.ResourceID, data)
}

// auditAppOpen audits app.open of p on a resource with data.
func auditAppOpen(ctx context.Context, tx pgx.Tx, p principal.Principal, resourceID uuid.UUID, data map[string]any) error {
	return auditlog.Write(ctx, tx, auditlog.Event{
		OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: "app.open",
		TargetType: "resource", TargetID: resourceID.String(), Data: data,
	})
}

// randomToken is 32 random bytes in base64url without padding (43 chars).
func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails: crypto/rand aborts the program instead
	return base64.RawURLEncoding.EncodeToString(b)
}

// hashOf is the SHA-256 of a code, state or token as stored.
func hashOf(v string) []byte { h := sha256.Sum256([]byte(v)); return h[:] }

// appSessionOf is the AppSession of a row.
func appSessionOf(r dbq.AppSession) AppSession {
	return AppSession{ID: r.ID, OrgID: r.OrgID, UserID: r.UserID, ResourceID: r.ResourceID, GatewayID: r.GatewayID,
		UserSessionID: r.UserSessionID, CLISessionID: r.CliSessionID, AgentRunID: r.AgentRunID, ExpiresAt: r.ExpiresAt}
}

// RedeemAppCode spends a login code once, only with its state, for its
// resource in its pool before it expires, and opens an app session of the
// code's browser session; it returns the session and its token, which is
// stored only as a hash. Any mismatch is ErrPermissionDenied and leaves
// the code unspent. App sessions expired over seven days ago go.
func (s *Service) RedeemAppCode(ctx context.Context, orgID, gatewayID, resourceID uuid.UUID, code, state string) (AppSession, string, error) {
	token := randomToken()
	var row dbq.AppSession
	err := dbx.InOrg(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) (err error) {
		q := dbq.New(tx)
		row, err = q.RedeemAppLoginCode(ctx, dbq.RedeemAppLoginCodeParams{
			CodeHash: hashOf(code), StateHash: hashOf(state), OrgID: orgID, ResourceID: resourceID, GatewayID: gatewayID,
			TokenHash: hashOf(token), MaxSecs: AppMaxDuration.Seconds(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return errAppCode
		}
		if err != nil {
			return err
		}
		return q.DeleteStaleAppSessions(ctx, orgID)
	})
	if err != nil {
		return AppSession{}, "", err
	}
	return appSessionOf(row), token, nil
}

// RedeemAppToken is the app session of an access token (by its hash) of a
// live CLI session of sub's user for a resource of the pool, made on first
// use and reused while live; it ends when the token expires or after the
// resource's max_duration. Anything else is ErrPermissionDenied.
func (s *Service) RedeemAppToken(ctx context.Context, orgID, gatewayID, resourceID uuid.UUID, tokenHash [32]byte, sub TokenSubject) (AppSession, error) {
	if sub.CLISessionID == uuid.Nil {
		return AppSession{}, errAppToken
	}
	var row dbq.AppSession
	err := dbx.InOrg(ctx, s.pool, orgID, sub.UserID, func(tx pgx.Tx) (err error) {
		q := dbq.New(tx)
		row, err = q.InsertAppTokenSession(ctx, dbq.InsertAppTokenSessionParams{
			TokenHash: tokenHash[:], AgentRunID: sub.AgentRunID, Expiry: sub.Expiry, MaxSecs: AppMaxDuration.Seconds(),
			CliSessionID: sub.CLISessionID, UserID: sub.UserID, ResourceID: resourceID, OrgID: orgID, GatewayID: gatewayID,
		})
		if errors.Is(err, pgx.ErrNoRows) { // its hash has one already (also from a concurrent call), or the resource is not in the pool
			row, err = q.AppTokenSession(ctx, dbq.AppTokenSessionParams{TokenHash: tokenHash[:], OrgID: orgID, UserID: sub.UserID,
				CliSessionID: sub.CLISessionID, ResourceID: resourceID, GatewayID: gatewayID})
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return errAppToken
		}
		return err
	})
	if err != nil {
		return AppSession{}, err
	}
	return appSessionOf(row), nil
}

// CheckAppSession is the live app session of a token hash in the pool and
// marks it seen, in one asynchronously committed statement: not revoked,
// not expired, seen within the idle timeout and, from a token, its CLI
// session not revoked; else ErrNotFound.
func (s *Service) CheckAppSession(ctx context.Context, orgID, gatewayID uuid.UUID, tokenHash [32]byte) (AppSession, error) {
	var row dbq.AppSession
	err := dbx.WriteInOrgAsync(s.pool, orgID, uuid.Nil, func(r *dbx.Read) (err error) {
		row, err = dbq.New(r).TouchAppSession(ctx, dbq.TouchAppSessionParams{
			TokenHash: tokenHash[:], OrgID: orgID, GatewayID: gatewayID, IdleSecs: cmp.Or(s.apps.idle, AppIdleTimeout).Seconds(),
		})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return AppSession{}, errNoAppSession
	}
	if err != nil {
		return AppSession{}, err
	}
	return appSessionOf(row), nil
}
