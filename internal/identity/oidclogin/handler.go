package oidclogin

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/zitadel/oidc/v3/pkg/client/rp"
	httphelper "github.com/zitadel/oidc/v3/pkg/http"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/safehttp"
)

// Login cookies besides rp's "state" and "pkce"; all live 10 minutes on /api/oidc/.
const (
	nonceCookie = "werbot_oidc_nonce"
	nextCookie  = "werbot_oidc_next"
	cookieTTL   = 10 * 60
	loginFailed = "/login?error=oidc"
)

type handler struct {
	svc     *identity.Service
	store   IdPStore
	cfg     Config
	cookies *httphelper.CookieHandler
}

// Handler serves GET /api/oidc/{idp_id}/start?next= and GET /api/oidc/callback.
// Start sends the browser to the IdP with state "<idp_id>.<random>", PKCE
// S256 and a nonce, kept in signed and encrypted cookies; the callback checks
// all three, links the account by verified email only and sets the session
// cookie (no Werbot second factor: owner decision O1).
func Handler(s *identity.Service, store IdPStore, cfg Config) http.Handler {
	opts := []httphelper.CookieHandlerOpt{httphelper.WithMaxAge(cookieTTL), httphelper.WithPath("/api/oidc/")}
	if !cfg.SecureCookies {
		opts = append(opts, httphelper.WithUnsecure())
	}
	h := &handler{svc: s, store: store, cfg: cfg, cookies: httphelper.NewCookieHandler(cfg.HashKey, cfg.BlockKey, opts...)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/oidc/{idp_id}/start", h.start)
	mux.HandleFunc("GET /api/oidc/callback", h.callback)
	return mux
}

// start redirects to the IdP; an unknown or disabled IdP is 404, an
// unreachable one goes back to the login page.
func (h *handler) start(w http.ResponseWriter, r *http.Request) {
	idp, ok := h.lookup(r.Context(), r.PathValue("idp_id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	party, _, err := h.party(r.Context(), idp)
	if err != nil {
		h.fail(w, r, idp, "discovery", err)
		return
	}
	nonce := random()
	if err := errors.Join(h.cookies.SetCookie(w, nonceCookie, nonce),
		h.cookies.SetCookie(w, nextCookie, SafeNext(r.URL.Query().Get("next")))); err != nil {
		h.fail(w, r, idp, "cookie", err)
		return
	}
	state := func() string { return idp.ID.String() + "." + random() }
	rp.AuthURLHandler(state, party, rp.WithURLParam("nonce", nonce))(w, r)
}

// callback checks the state cookie before anything else: a foreign or
// missing state, a missing nonce cookie, a PKCE or nonce mismatch are 400.
// A response of another issuer goes back to the login page before the code
// is exchanged.
func (h *handler) callback(w http.ResponseWriter, r *http.Request) {
	state, err := h.cookies.CheckQueryCookie(r, "state")
	if err != nil {
		badRequest(w)
		return
	}
	nonce, err := h.cookies.CheckCookie(r, nonceCookie)
	if err != nil {
		badRequest(w)
		return
	}
	prefix, _, _ := strings.Cut(state, ".")
	idp, ok := h.lookup(r.Context(), prefix)
	if !ok {
		http.Redirect(w, r, loginFailed, http.StatusFound)
		return
	}
	party, issRequired, err := h.party(r.Context(), idp,
		rp.WithVerifierOpts(rp.WithNonce(func(context.Context) string { return nonce })),
		rp.WithErrorHandler(func(w http.ResponseWriter, r *http.Request, _, _, _ string) {
			http.Redirect(w, r, loginFailed, http.StatusFound)
		}),
		rp.WithUnauthorizedHandler(func(w http.ResponseWriter, _ *http.Request, _, _ string) { badRequest(w) }))
	if err != nil {
		h.fail(w, r, idp, "discovery", err)
		return
	}
	if err := checkIss(r.URL.Query(), idp.Issuer, issRequired); err != nil {
		h.fail(w, r, idp, "issuer", err)
		return
	}
	rp.CodeExchangeHandler(h.finish(idp), party)(w, r)
}

// lookup returns the IdP rawID when it may sign users in. One that cannot be
// read is logged, unless the browser left: it gets the answer for an unknown IdP.
func (h *handler) lookup(ctx context.Context, rawID string) (idp IdP, ok bool) {
	id, err := uuid.Parse(rawID)
	if err != nil {
		return IdP{}, false
	}
	idp, err = h.store.Get(ctx, id)
	if err != nil && !errors.Is(err, errNotFound) && !errors.Is(ctx.Err(), context.Canceled) {
		attrs := []any{"idp_id", id, "err", err}
		if idp.OrgID != uuid.Nil { // known once the row is read
			attrs = append(attrs, "org_id", idp.OrgID)
		}
		slog.Default().Warn("oidc login: identity provider not readable", attrs...)
	}
	return idp, err == nil && idp.Enabled
}

// party runs discovery of idp (no cache: an unreachable IdP refuses the login).
func (h *handler) party(ctx context.Context, idp IdP, opts ...rp.Option) (_ rp.RelyingParty, issRequired bool, _ error) {
	return relyingParty(ctx, h.cfg, idp, append(opts, rp.WithPKCE(h.cookies))...)
}

// defaultClient is the client of a Config without one. An identity provider may be at a
// private address, so nothing but the size of its headers is as in safehttp.
var defaultClient = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxResponseHeaderBytes = safehttp.MaxHeaderBytes
	return &http.Client{Timeout: 10 * time.Second, Transport: t}
}()

// relyingParty runs discovery of idp over the client of cfg, its ID tokens
// guarded by idTokenGuard. issRequired: discovery advertises the iss parameter.
func relyingParty(ctx context.Context, cfg Config, idp IdP, opts ...rp.Option) (_ rp.RelyingParty, issRequired bool, _ error) {
	client, guard := guardIDTokens(cmp.Or(cfg.HTTPClient, defaultClient))
	opts = append(opts, rp.WithHTTPClient(client))
	party, err := rp.NewRelyingPartyOIDC(ctx, idp.Issuer, idp.ClientID, idp.ClientSecret, cfg.redirectURI(), idp.Scopes, opts...)
	return party, guard.issRequired.Load(), err
}

// fail logs why the login of idp stopped (never a token or secret), deletes
// the login cookies, so the attempt cannot be continued, and sends the
// browser back to the login page.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, idp IdP, step string, err error) {
	slog.Default().Warn("oidc login failed", "idp_id", idp.ID, "step", step, "err", err)
	for _, name := range []string{"state", "pkce", nonceCookie, nextCookie} {
		h.cookies.DeleteCookie(w, name)
	}
	http.Redirect(w, r, identity.LoginPage(loginFailed, err), http.StatusFound) //nolint:gosec // LoginPage is one of three fixed pages of this origin
}

func badRequest(w http.ResponseWriter) { http.Error(w, "oidc login refused", http.StatusBadRequest) }

// random is 32 random bytes, base64url.
func random() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// SafeNext mirrors web/src/lib/next.ts: a path from the root of this origin
// without "//", "/\" or control characters; anything else is "/".
func SafeNext(s string) string {
	if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.HasPrefix(s, "/\\") ||
		strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "/"
	}
	return s
}
