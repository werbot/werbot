package credential

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/credential/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// errorCode is an authorization error passed on to the web UI: an error
// code (stricter than RFC 6749 §4.1.2.1, so no sentence reaches the UI).
var errorCode = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// errTryAgain means that the code was not used, because the key of the
// organization could not be read now.
var errTryAgain = errors.New("mcp upstream: the code was not used")

// CallbackHandler completes an authorization (GET /api/mcp-upstream/callback)
// for the member of the cookie session who started it: it exchanges the
// code, stores the tokens and sends the browser back to the web UI.
func (u *Upstream) CallbackHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := principal.From(r.Context())
		if !ok || p.SessionID == uuid.Nil {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		q := r.URL.Query()
		if e := q.Get("error"); e != "" {
			if !errorCode.MatchString(e) {
				e = "server_error"
			}
			u.back(w, r, "mcp_error", e)
			return
		}
		st, err := openState(u.s.box, q.Get("state"), p)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if iss := q.Get("iss"); (iss != "" || st.Iss) && iss != st.Issuer {
			http.Error(w, "issuer mismatch", http.StatusBadRequest)
			return
		}
		name, err := u.complete(r.Context(), p, st, q.Get("code"))
		if err != nil {
			slog.ErrorContext(r.Context(), "mcp upstream: authorization not completed", "resource_id", st.Resource, "err", err)
			u.back(w, r, "mcp_error", callbackCode(err))
			return
		}
		u.back(w, r, "mcp_connected", name)
	})
}

// callbackCode is the error code the browser gets for err of complete.
func callbackCode(err error) string {
	if errors.Is(err, errTryAgain) {
		return "try_again"
	}
	return "server_error"
}

// back redirects to the web UI with one query parameter.
func (u *Upstream) back(w http.ResponseWriter, r *http.Request, key, value string) {
	http.Redirect(w, r, strings.TrimRight(u.cfg.WebURL, "/")+"/?"+url.Values{key: {value}}.Encode(), http.StatusSeeOther)
}

// exchanger is the client that exchanges the code of st at endpoint, once the
// tokens it gets can be stored: the exchange spends the code. The client secret
// is opened first, because sealing makes a new key for an organization that lost
// its own. Only a key that could not be read now is errTryAgain: a lost key or a
// damaged client secret needs an admin.
func (u *Upstream) exchanger(ctx context.Context, st upstreamState, res MCPUpstream, endpoint string) (tokenClient, error) {
	secret, err := u.secret(ctx, st.Org, res, st.ClientID)
	if err == nil {
		err = u.s.canSeal(ctx, st.Org)
	}
	if errors.Is(err, apperr.ErrUnavailable) {
		return tokenClient{}, fmt.Errorf("%w: %w", errTryAgain, err)
	}
	if err != nil {
		return tokenClient{}, err
	}
	return tokenClient{endpoint: endpoint, id: st.ClientID, method: st.Auth, secret: secret}, nil
}

// complete exchanges code for the state's tokens, once p may still connect
// to the resource, its config is the one Connect used and its authorization
// server (discovered again) is the state's issuer, and stores them with the
// audit event in one transaction; it returns the resource name.
func (u *Upstream) complete(ctx context.Context, p principal.Principal, st upstreamState, code string) (string, error) {
	if code == "" {
		return "", precondition("authorization response has no code")
	}
	res, err := u.target(ctx, p, st.Resource) // access may have ended since Connect
	if err != nil {
		return "", err
	}
	if !st.sameResource(res) {
		return "", precondition("mcp resource changed during authorization")
	}
	_, asm, err := u.discover(ctx, res.URL) // the token endpoint never comes from the request
	if err != nil {
		return "", err
	}
	if asm.Issuer != st.Issuer {
		return "", precondition("upstream authorization server changed during authorization")
	}
	tc, err := u.exchanger(ctx, st, res, asm.TokenEndpoint)
	if err != nil {
		return "", err
	}
	t, err := u.token(ctx, tc, url.Values{"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {u.redirectURI()}, "code_verifier": {st.Verifier}, "resource": {res.URL}})
	if err != nil {
		return "", err
	}
	scope := t.Scope
	if scope == "" {
		scope = st.Scope
	}
	row := stored{org: st.Org, user: st.User, resource: st.Resource, clientID: st.ClientID, issuer: st.Issuer,
		access: t.AccessToken, refresh: t.RefreshToken, expiresIn: t.ExpiresIn, scopes: strings.Fields(scope)}
	return res.Name, notFound(u.s.tx(ctx, st.Org, func(s *dbq.Queries, tx pgx.Tx) error {
		if _, err := u.save(ctx, s, row); err != nil {
			return err
		}
		return upstreamAudit(ctx, tx, st.Org, &st.User, st.Resource, "mcp_upstream.connect", nil)
	}))
}
