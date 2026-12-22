package httpsfront

import (
	"net/http"
	"strings"
)

// TokenHeader carries an access token (CLI, CI) the server redeems for an
// app session.
const TokenHeader = "Werbot-Token" //nolint:gosec // header name, not a credential

// BearerAppToken is the optional interface of a connector whose clients send
// the app session token as Authorization: Bearer.
type BearerAppToken interface {
	AcceptsBearerAppToken() bool
}

// token is an app session token and how the request carried it.
type token struct {
	value  string
	header bool // TokenHeader: an access token the server redeems first
}

// tokenOf is the token of r: the cookie, else TokenHeader, else a bearer
// token when rt takes one. Such a route ignores the cookie: a page of another
// application of the domain could make a browser send it. TokenHeader and a
// bearer token taken leave the request: they never reach the app.
func tokenOf(r *http.Request, rt Route) (token, bool) {
	h := r.Header.Get(TokenHeader)
	r.Header.Del(TokenHeader)
	if c, err := r.Cookie(CookieName); err == nil && c.Value != "" && !rt.Bearer {
		return token{value: c.Value}, true
	}
	if h != "" {
		return token{value: h, header: true}, true
	}
	if b, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && rt.Bearer && b != "" {
		r.Header.Del("Authorization")
		return token{value: b}, true
	}
	return token{}, false
}
