package oauth

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/werbot/werbot/internal/identity/oauth/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// errAuthRequestNotFound is what op shows when the callback id is unknown.
var errAuthRequestNotFound = errors.New("auth request not found")

// authRequest is an oauth_auth_request row as op.AuthRequest. codeHash is
// set when it was found by its code: the exchange consumes only that code.
type authRequest struct {
	dbq.GetAuthRequestRow
	codeHash []byte
}

var _ op.AuthRequest = (*authRequest)(nil)

func (a *authRequest) GetID() string                    { return a.ID.String() }
func (*authRequest) GetACR() string                     { return "" }
func (*authRequest) GetAMR() []string                   { return nil }
func (*authRequest) GetAuthTime() time.Time             { return time.Time{} }
func (a *authRequest) GetClientID() string              { return a.ClientID }
func (a *authRequest) GetRedirectURI() string           { return a.RedirectUri }
func (*authRequest) GetResponseType() oidc.ResponseType { return oidc.ResponseTypeCode }
func (*authRequest) GetResponseMode() oidc.ResponseMode { return oidc.ResponseModeQuery }
func (a *authRequest) GetScopes() []string              { return a.Scopes }
func (a *authRequest) GetState() string                 { return a.State }
func (a *authRequest) Done() bool                       { return a.GetAuthRequestRow.Done }

// GetNonce is the nonce of an application's request; other clients' is not stored.
func (a *authRequest) GetNonce() string {
	if a.Nonce == nil {
		return ""
	}
	return *a.Nonce
}

// GetCodeChallenge is nil for an application's request without PKCE.
func (a *authRequest) GetCodeChallenge() *oidc.CodeChallenge {
	if a.CodeChallenge == "" {
		return nil
	}
	return &oidc.CodeChallenge{Challenge: a.CodeChallenge, Method: oidc.CodeChallengeMethodS256}
}

// GetAudience: a URL client's tokens are for its resource (MCPResource), an
// application's for the application alone.
func (a *authRequest) GetAudience() []string {
	if a.ClientKind == ClientKindApp {
		return []string{a.ClientID}
	}
	if a.ClientKind == ClientKindCIMD && a.resource() != "" {
		return []string{a.resource()}
	}
	return []string{Audience}
}

// resource is the stored resource, "" without one.
func (a *authRequest) resource() string {
	if a.Resource == nil {
		return ""
	}
	return *a.Resource
}

func (a *authRequest) GetSubject() string {
	if a.UserID == nil {
		return ""
	}
	return a.UserID.String()
}

// mcpAgent is the agent of a URL client's approved request; nil for werbot-cli.
func (a *authRequest) mcpAgent() *uuid.UUID {
	if a.ClientKind != ClientKindCIMD {
		return nil
	}
	return a.AgentID
}

// orgID is the organization the request was approved in.
func (a *authRequest) orgID() uuid.UUID {
	if a.OrgID == nil {
		return uuid.Nil
	}
	return *a.OrgID
}

func hashSecret(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

// CreateAuthRequest implements op.Storage. op has already checked the client
// and reqInfo the redirect_uri; here: PKCE (checkPKCE), the scopes and the
// resource of the client (checkClientRequest). Errors go to the (valid) redirect_uri.
func (s *storage) CreateAuthRequest(ctx context.Context, req *oidc.AuthRequest, _ string) (op.AuthRequest, error) {
	ri := requestInfo(ctx)
	if err := checkPKCE(req, ri.app); err != nil {
		return nil, err
	}
	a := &authRequest{GetAuthRequestRow: dbq.GetAuthRequestRow{
		ClientID: req.ClientID, ClientKind: ClientKindCLI, RedirectUri: req.RedirectURI, CodeChallenge: req.CodeChallenge, State: req.State,
	}}
	if err := s.checkClientRequest(ri, req, a); err != nil {
		return nil, err
	}
	hostname := ri.hostname
	if a.ClientKind == ClientKindCIMD {
		hostname = cleanText(ri.cimd.ClientName, maxHostname) // the cli_session's hostname
	}
	err := dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		var err error
		a.ID, err = dbq.New(tx).CreateAuthRequest(ctx, dbq.CreateAuthRequestParams{
			ClientID: a.ClientID, ClientKind: a.ClientKind, Resource: a.Resource, RedirectUri: req.RedirectURI,
			CodeChallenge: req.CodeChallenge, Scopes: a.Scopes, State: req.State, ClientHostname: hostname, ClientIp: ri.ipPtr(), OrgHint: ri.orgHint, Nonce: a.Nonce,
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	return a, nil
}

// checkPKCE: a challenge with method S256; only an application client whose
// PKCE rule is off (app) may send neither.
func checkPKCE(req *oidc.AuthRequest, app *AppClient) error {
	if req.CodeChallenge != "" && req.CodeChallengeMethod == oidc.CodeChallengeMethodS256 {
		return nil
	}
	if app != nil && !app.PKCE && req.CodeChallenge == "" && req.CodeChallengeMethod == "" {
		return nil
	}
	return oidc.ErrInvalidRequest().WithDescription("PKCE S256 required")
}

// checkClientRequest sets the scopes, kind and resource of a: werbot-cli
// has the CLI scopes and no resource; a URL client (resolved by withReqInfo)
// scope mcp, optionally openid and offline_access (always added), and the
// resource MCPResource once; an application client as checkAppRequest says.
func (s *storage) checkClientRequest(ri *reqInfo, req *oidc.AuthRequest, a *authRequest) error {
	if req.ClientID == ClientCLI {
		if err := checkScopes(req.Scopes); err != nil {
			return err
		}
		if !resourceOK(ri.resources, "", false) {
			return errInvalidTarget()
		}
		a.Scopes = req.Scopes
		return nil
	}
	if ri.app != nil && ri.app.ClientID == req.ClientID {
		return checkAppRequest(ri, req, a)
	}
	if ri.cimd == nil || ri.cimd.ClientID != req.ClientID {
		return oidc.ErrInvalidClient().WithDescription("unknown client")
	}
	scopes, err := mcpScopes(req.Scopes)
	if err != nil {
		return err
	}
	if !resourceOK(ri.resources, s.mcpResource, false) {
		return errInvalidTarget()
	}
	a.ClientKind, a.Resource, a.Scopes = ClientKindCIMD, &s.mcpResource, scopes
	return nil
}

// mcpScopes: mcp, at most openid and offline_access besides; offline_access
// is added (the client lives on its refresh token).
func mcpScopes(scopes []string) ([]string, error) {
	if !slices.Contains(scopes, ScopeMCP) || slices.ContainsFunc(scopes, func(sc string) bool {
		return sc != ScopeMCP && sc != oidc.ScopeOpenID && sc != oidc.ScopeOfflineAccess
	}) {
		return nil, oidc.ErrInvalidScope().WithDescription("scope must be mcp, optionally with openid and offline_access")
	}
	if !slices.Contains(scopes, oidc.ScopeOfflineAccess) {
		scopes = append(scopes, oidc.ScopeOfflineAccess)
	}
	return scopes, nil
}

// checkScopes: offline_access (the CLI lives on its refresh token), at most openid besides.
func checkScopes(scopes []string) error {
	if !slices.Contains(scopes, oidc.ScopeOfflineAccess) ||
		slices.ContainsFunc(scopes, func(sc string) bool { return sc != oidc.ScopeOpenID && sc != oidc.ScopeOfflineAccess }) {
		return oidc.ErrInvalidScope().WithDescription("scope must be offline_access, optionally with openid")
	}
	return nil
}

// AuthRequestByID implements op.Storage. Ended requests are found too: op
// needs their redirect_uri to report the end. An application's request is
// found only while checkAppCallback lets op redirect to it.
func (s *storage) AuthRequestByID(ctx context.Context, id string) (op.AuthRequest, error) {
	uid, err := uuid.Parse(id)
	if err != nil {
		return nil, errAuthRequestNotFound
	}
	a, err := s.findAuthRequest(ctx, nil, func(q *dbq.Queries) (dbq.GetAuthRequestRow, error) { return q.GetAuthRequest(ctx, uid) })
	if err == nil {
		err = s.checkAppCallback(ctx, a)
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}

// AuthRequestByCode implements op.Storage: a live request by its code's hash.
func (s *storage) AuthRequestByCode(ctx context.Context, code string) (op.AuthRequest, error) {
	h := hashSecret(code)
	a, err := s.findAuthRequest(ctx, h, func(q *dbq.Queries) (dbq.GetAuthRequestRow, error) {
		r, err := q.GetAuthRequestByCode(ctx, h)
		return dbq.GetAuthRequestRow(r), err
	})
	if err != nil {
		return nil, err
	}
	return a, nil
}

func (s *storage) findAuthRequest(ctx context.Context, codeHash []byte, get func(*dbq.Queries) (dbq.GetAuthRequestRow, error)) (*authRequest, error) {
	a := &authRequest{codeHash: codeHash}
	err := dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		var err error
		a.GetAuthRequestRow, err = get(dbq.New(tx))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errAuthRequestNotFound
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}

// SaveAuthCode implements op.Storage: only an approved, live request gets a
// code; a second callback replaces the first code.
func (s *storage) SaveAuthCode(ctx context.Context, id, code string) error {
	uid, err := uuid.Parse(id)
	if err != nil {
		return errAuthRequestNotFound
	}
	return dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		n, err := dbq.New(tx).SaveAuthCode(ctx, dbq.SaveAuthCodeParams{ID: uid, CodeHash: hashSecret(code)})
		if err == nil && n == 0 {
			return oidc.ErrInteractionRequired().WithDescription("the request is not approved or has ended")
		}
		return err
	})
}

// DeleteAuthRequest implements op.Storage. op calls it after the exchange,
// which already consumed the row: a missing row is not an error.
func (s *storage) DeleteAuthRequest(ctx context.Context, id string) error {
	uid, err := uuid.Parse(id)
	if err != nil {
		return nil
	}
	return dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		return dbq.New(tx).DeleteAuthRequest(ctx, uid)
	})
}
