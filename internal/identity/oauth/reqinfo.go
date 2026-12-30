package oauth

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"unicode"

	"github.com/zitadel/oidc/v3/pkg/oidc"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
)

const (
	maxBody     = 64 << 10 // bytes of an /oauth/ form
	maxHostname = 255      // bytes of werbot_hostname
)

// reqInfo is what the storage needs from the HTTP request op is serving:
// the CLI's reported hostname, its address and the organization it asks for
// (werbot_org), and the approved device code a poll found (op hands the
// token step only a *op.DeviceAuthorizationState). A token exchange also
// carries werbot_client and werbot_reason, and its grant from the validate
// step to the token step. resources are the resource parameters (RFC 8707);
// cimd is the document of a URL client and app the application client on
// /oauth/authorize; proof is the callbackProof an application's callback brings.
// busy is set by the storage for busyAnswer.
type reqInfo struct {
	hostname       string
	orgHint        string
	ip             netip.Addr
	device         *deviceGrant
	exchange       bool
	client, reason string
	grant          *agentGrant
	resources      []string
	cimd           *ClientMetadata
	app            *AppClient
	proof          string
	busy           bool
}

type reqInfoKey struct{}

// requestInfo returns the reqInfo of the request in ctx (zero outside one).
func requestInfo(ctx context.Context) *reqInfo {
	if ri, ok := ctx.Value(reqInfoKey{}).(*reqInfo); ok {
		return ri
	}
	return &reqInfo{}
}

// ipPtr is the client address for a nullable column: nil when unknown.
func (ri *reqInfo) ipPtr() *netip.Addr {
	if !ri.ip.IsValid() {
		return nil
	}
	return &ri.ip
}

// withReqInfo runs before op: it caps and reads the form, refuses an
// authorization request whose client or redirect_uri is not exactly
// werbot-cli on a loopback /callback, or a URL client of clients (nil: none)
// on one of its document's redirect_uris, or an application client of st on a
// registered one (400, never a redirect to it; 429 or 503 when a document may
// not be fetched now), and records reqInfo.
func withReqInfo(clients ClientResolver, st *storage, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := readForm(w, r); err != nil {
			status := http.StatusBadRequest
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, "invalid request", status)
			return
		}
		ri := &reqInfo{
			hostname: cleanText(r.Form.Get("werbot_hostname"), maxHostname), orgHint: cleanText(r.Form.Get("werbot_org"), maxOrgHint),
			ip: clientip.From(r.Context()), resources: r.Form["resource"],
			proof: r.Form.Get("proof"),
		}
		if r.URL.Path == "/oauth/authorize" {
			if status := authorizeTarget(r.Context(), clients, st, r.Form, ri); status != 0 {
				refuseAuthorize(w, status)
				return
			}
		}
		if r.URL.Path == "/oauth/token" && r.Form.Get("grant_type") == string(oidc.GrantTypeTokenExchange) {
			exchangeInfo(r, ri)
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), reqInfoKey{}, ri)))
	})
}

// readForm parses the parameters of r, up to maxBody, and drops every name
// that is not lower-case ASCII: op matches names without regard to letter
// case, the checks before it do not, and both have to read the same ones. With
// the form filled here op reads no multipart body.
func readForm(w http.ResponseWriter, r *http.Request) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseForm(); err != nil {
		return err
	}
	for _, form := range []url.Values{r.Form, r.PostForm} {
		maps.DeleteFunc(form, func(name string, _ []string) bool {
			return strings.ContainsFunc(name, func(c rune) bool { return c > unicode.MaxASCII || unicode.IsUpper(c) })
		})
	}
	return nil
}

// authorizeTarget checks the client and redirect_uri of an authorization
// request: an application client through validAppAuthorize, a URL client
// (clients set) through validCIMDAuthorize, anything else through
// validAuthorizeTarget; ri keeps the client. The status is 0 when the request
// may go on, else its refusal.
func authorizeTarget(ctx context.Context, clients ClientResolver, st *storage, form url.Values, ri *reqInfo) (status int) {
	switch id := form.Get("client_id"); {
	case strings.HasPrefix(id, AppClientPrefix):
		ri.app, status = st.validAppAuthorize(ctx, form)
	case clients != nil && id != ClientCLI:
		ri.cimd, status = validCIMDAuthorize(ctx, clients, form)
	case !validAuthorizeTarget(form):
		status = http.StatusBadRequest
	}
	return status
}

// refuseAuthorize answers a refused authorization request without a redirect.
func refuseAuthorize(w http.ResponseWriter, status int) {
	if status != http.StatusBadRequest {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "client metadata cannot be fetched now", status)
		return
	}
	http.Error(w, "invalid client_id or redirect_uri", status)
}

// validCIMDAuthorize: one client_id whose document resolves and one
// redirect_uri the document lists (byte for byte; loopback http any port).
// op takes the last of repeated values, so both are single here; the
// resource is checked by CreateAuthRequest, after which errors may go to the
// redirect_uri.
// A fetch over the per-IP limit is 429, a limiter error 503 (no fetch).
func validCIMDAuthorize(ctx context.Context, clients ClientResolver, form url.Values) (*ClientMetadata, int) {
	if len(form["client_id"]) != 1 || len(form["redirect_uri"]) != 1 {
		return nil, http.StatusBadRequest
	}
	md, err := clients.Resolve(ctx, form.Get("client_id"))
	switch {
	case errors.Is(err, apperr.ErrResourceExhausted):
		return nil, http.StatusTooManyRequests
	case errors.Is(err, apperr.ErrUnavailable):
		return nil, http.StatusServiceUnavailable
	case err != nil:
		slog.InfoContext(ctx, "oauth: client refused", "client_id", form.Get("client_id"), "err", err)
		return nil, http.StatusBadRequest
	}
	if md.Kind != ClientKindCIMD || !redirectAllowed(md.RedirectURIs, form.Get("redirect_uri")) {
		return nil, http.StatusBadRequest
	}
	return md, 0
}

// validAuthorizeTarget: one client_id, werbot-cli, and one redirect_uri
// http://127.0.0.1 or http://[::1], any port, path /callback, nothing else.
// op takes the last of repeated values and accepts localhost and https, so
// both are checked here, before op can redirect anywhere.
func validAuthorizeTarget(form url.Values) bool {
	if len(form["client_id"]) != 1 || form.Get("client_id") != ClientCLI || len(form["redirect_uri"]) != 1 {
		return false
	}
	u, err := url.Parse(form.Get("redirect_uri"))
	if err != nil || u.Scheme != "http" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.EscapedPath() != "/callback" {
		return false
	}
	h := u.Hostname()
	return h == "127.0.0.1" || h == "::1"
}

// exchangeInfo records a token exchange: werbot_client and werbot_reason
// without control characters (checked by the storage). op reads the exchange
// client from Basic auth only, so one form client_id werbot-cli becomes Basic
// werbot-cli with an empty secret when the request has no Authorization.
func exchangeInfo(r *http.Request, ri *reqInfo) {
	ri.exchange = true
	ri.client, ri.reason = dropControl(r.Form.Get("werbot_client")), dropControl(r.Form.Get("werbot_reason"))
	if len(r.Form["client_id"]) == 1 && r.Form.Get("client_id") == ClientCLI && r.Header.Get("Authorization") == "" {
		r.SetBasicAuth(ClientCLI, "")
	}
}

// cleanText drops control characters and keeps at most limit bytes of valid
// UTF-8.
func cleanText(s string, limit int) string {
	s = dropControl(s)
	if len(s) > limit {
		s = s[:limit]
	}
	return strings.ToValidUTF8(s, "")
}

// dropControl removes control characters.
func dropControl(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}
