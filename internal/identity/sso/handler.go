// Package sso serves the browser logins of the module connectors under
// /api/sso/: start redirects to the identity provider, the callback checks
// its answer through the connector and opens the session.
package sso

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	httphelper "github.com/zitadel/oidc/v3/pkg/http"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oidclogin"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/nextpath"
	"github.com/werbot/werbot/internal/platform/rate"
	"github.com/werbot/werbot/sdk"
)

// MaxCallbackBody bounds the body of a callback (a SAML POST binding form).
const MaxCallbackBody = 512 << 10

const (
	nextCookie  = "werbot_sso_next"
	cookieTTL   = 10 * 60
	loginFailed = "/login?error=sso"
)

type handler struct {
	svc     *identity.Service
	pool    *pgxpool.Pool
	cookies *httphelper.CookieHandler
}

// Handler serves GET /api/sso/{kind}/{idp_id}/start?next= and
// GET|POST /api/sso/{kind}/callback for the connectors of s. The next path
// lives in the signed and encrypted cookie werbot_sso_next on /api/sso/:
// SameSite=None and Secure when the web URL is https (the identity provider
// may POST back cross-site), SameSite=Lax otherwise, as the SAML request cookie. Both routes count
// login:ip:<ip> as Login does.
func Handler(s *identity.Service, pool *pgxpool.Pool, cfg oidclogin.Config) http.Handler {
	opts := []httphelper.CookieHandlerOpt{httphelper.WithMaxAge(cookieTTL), httphelper.WithPath("/api/sso/")}
	if strings.HasPrefix(cfg.WebURL, "https://") {
		opts = append(opts, httphelper.WithSameSite(http.SameSiteNoneMode))
	} else {
		opts = append(opts, httphelper.WithUnsecure())
	}
	h := &handler{svc: s, pool: pool, cookies: httphelper.NewCookieHandler(cfg.HashKey, cfg.BlockKey, opts...)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/sso/{kind}/{idp_id}/start", h.start)
	mux.HandleFunc("GET /api/sso/{kind}/callback", h.callback)
	mux.HandleFunc("POST /api/sso/{kind}/callback", h.callback)
	return mux
}

// start counts the request, keeps next and lets the connector redirect to
// the identity provider. An unknown kind or id and a connector without
// redirect logins are 404, an unlicensed one 403 "feature not licensed"; any
// other failure goes back to the login page.
func (h *handler) start(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	if err := h.limit(r); err != nil {
		h.fail(w, r, kind, uuid.Nil, "limit", err)
		return
	}
	c, ok := h.svc.Connector(kind)
	id, err := uuid.Parse(r.PathValue("idp_id"))
	if !ok || err != nil {
		http.NotFound(w, r)
		return
	}
	if err := h.cookies.SetCookie(w, nextCookie, nextpath.Safe(r.URL.Query().Get("next"))); err != nil {
		h.fail(w, r, kind, id, "cookie", err)
		return
	}
	err = c.Begin(r.Context(), id, w, r)
	switch {
	case err == nil:
	case errors.Is(err, sdk.ErrNotFound), errors.Is(err, sdk.ErrNotSupported), errors.Is(err, apperr.ErrNotFound):
		http.NotFound(w, r)
	case errors.Is(err, apperr.ErrPermissionDenied):
		http.Error(w, "feature not licensed", http.StatusForbidden)
	default:
		h.fail(w, r, kind, id, "begin", err)
	}
}

// callback checks the identity provider's answer with the connector, signs
// the user in (kind and redirect login set by the core, never a Werbot
// second factor) and redirects to the kept next path. Every failure, no
// account included, goes back to the login page.
func (h *handler) callback(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	c, ok := h.svc.Connector(kind)
	if !ok {
		h.fail(w, r, kind, uuid.Nil, "kind", sdk.ErrNotFound)
		return
	}
	if err := h.limit(r); err != nil {
		h.fail(w, r, kind, uuid.Nil, "limit", err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxCallbackBody)
	ref, id, err := c.Finish(r.Context(), r)
	if err != nil {
		h.fail(w, r, kind, uuid.Nil, "finish", err)
		return
	}
	ref.Kind, ref.Password = c.Kind(), false
	res, err := h.svc.ExternalLogin(r.Context(), ref, id, r.UserAgent())
	if err != nil {
		h.fail(w, r, kind, ref.IdPID, "login", err)
		return
	}
	next, _ := h.cookies.CheckCookie(r, nextCookie)
	h.cookies.DeleteCookie(w, nextCookie)
	h.svc.SetSessionCookie(w, res.Token)
	http.Redirect(w, r, nextpath.Safe(next), http.StatusFound) //nolint:gosec // nextpath.Safe keeps a path of this origin only
}

// limit counts the request in login:ip:<ip>.
func (h *handler) limit(r *http.Request) error {
	key := "login:ip:" + clientip.From(r.Context()).String()
	ok, err := rate.Allow(r.Context(), h.pool, key, identity.LoginPerIP, time.Minute)
	if err == nil && !ok {
		err = apperr.ErrResourceExhausted
	}
	return err
}

// fail logs why the login stopped (kind, idp_id when known, step and the
// reason: never the body, form values or cookies) and sends the browser back
// to the login page.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, kind string, idpID uuid.UUID, step string, err error) {
	args := []any{"kind", kind}
	if idpID != uuid.Nil {
		args = append(args, "idp_id", idpID)
	}
	slog.Default().Warn("sso login failed", append(args, "step", step, "err", err)...)
	http.Redirect(w, r, identity.LoginPage(loginFailed, err), http.StatusFound) //nolint:gosec // LoginPage is one of three fixed pages of this origin
}
