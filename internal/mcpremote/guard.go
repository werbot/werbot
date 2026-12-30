package mcpremote

import (
	"bytes"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/relay"
)

// guard checks a /mcp request before the go-sdk sees it, failing closed in
// order: method, Origin, Bearer token, scope, rate, body size, strict
// envelope, legacy headers.
type guard struct {
	v        TokenVerifier
	sdk      http.Handler
	allow    func(r *http.Request, key string) (bool, error)
	origins  []string // the allowed Origin values: the web UI's and the server's
	resource string
	prm      string // the resource_metadata of WWW-Authenticate
}

func newGuard(cfg Config, v TokenVerifier, sdk http.Handler) *guard {
	return &guard{v: v, sdk: sdk, resource: Resource(cfg.PublicURL), prm: `resource_metadata="` + resourceMetadataURL(cfg.PublicURL) + `"`,
		origins: []string{relay.Origin(cfg.WebURL), relay.Origin(cfg.PublicURL)},
		allow: func(r *http.Request, key string) (bool, error) {
			return cfg.Allow(r.Context(), key, defaultRate, time.Minute)
		}}
}

func (g *guard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if o, ok := r.Header["Origin"]; ok && !g.originAllowed(o) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	t, ok := g.authorize(w, r)
	if !ok || !g.limit(w, r, t) {
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	if !time.Now().Before(t.Expiry) { // while the body arrived; the run of a call looks at the session itself
		g.refuseToken(w)
		return
	}
	e, rerr := parseEnvelope(body)
	if rerr == nil {
		rerr = checkHeaders(r.Header, e)
	}
	if rerr != nil {
		writeRPCError(w, e.id, rerr)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body)) // the bytes the envelope was checked on
	g.sdk.ServeHTTP(w, r.WithContext(withToken(r.Context(), t)))
}

// originAllowed reports whether the Origin values o are one http(s) origin
// of the web UI or the server.
func (g *guard) originAllowed(o []string) bool {
	n := ""
	if len(o) == 1 {
		n = relay.Origin(o[0])
	}
	return n != "" && slices.Contains(g.origins, n)
}

// authorize verifies the Bearer token of r: an MCP access token of a URL
// client's agent for this resource, unexpired, with scope mcp. A missing
// token is 401 without an error, a refused one 401 invalid_token, a token
// without the scope 403 insufficient_scope.
func (g *guard) authorize(w http.ResponseWriter, r *http.Request) (Token, bool) {
	raw, ok := bearer(r.Header)
	if !ok {
		g.challenge(w, http.StatusUnauthorized, "")
		return Token{}, false
	}
	t, err := g.v.VerifyAccessToken(r.Context(), raw)
	if err != nil || t.Audience != g.resource || t.ClientKind != clientKindCIMD || t.AgentID == uuid.Nil ||
		t.CLISessionID == uuid.Nil || !time.Now().Before(t.Expiry) {
		g.refuseToken(w)
		return Token{}, false
	}
	if !slices.Contains(t.Scopes, scopeMCP) {
		g.challenge(w, http.StatusForbidden, `error="insufficient_scope", scope="mcp", `)
		return Token{}, false
	}
	return t, true
}

// refuseToken answers a request whose token is not or no longer valid.
func (g *guard) refuseToken(w http.ResponseWriter) {
	g.challenge(w, http.StatusUnauthorized, `error="invalid_token", `)
}

func (g *guard) challenge(w http.ResponseWriter, status int, params string) {
	w.Header().Set("WWW-Authenticate", "Bearer "+params+g.prm)
	http.Error(w, http.StatusText(status), status)
}

// bearer is the token of the one Authorization: Bearer header of h.
func bearer(h http.Header) (string, bool) {
	a := h.Values("Authorization")
	if len(a) != 1 {
		return "", false
	}
	scheme, raw, ok := strings.Cut(a[0], " ")
	return raw, ok && strings.EqualFold(scheme, "Bearer") && raw != "" && !strings.ContainsAny(raw, " \t")
}

// limit counts r against the client session of t: over the rate is 429, a
// limiter that fails refuses with 503.
func (g *guard) limit(w http.ResponseWriter, r *http.Request, t Token) bool {
	ok, err := g.allow(r, "mcp:"+t.CLISessionID.String())
	switch {
	case err != nil:
		http.Error(w, "rate limiter unavailable", http.StatusServiceUnavailable)
	case !ok:
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many requests", http.StatusTooManyRequests)
	}
	return err == nil && ok
}

// readBody reads at most MaxBody bytes of r; a larger body is 413.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxBody+1))
	switch {
	case err != nil:
		http.Error(w, "read the request body", http.StatusBadRequest)
		return nil, false
	case len(body) > MaxBody:
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return nil, false
	}
	return body, true
}
