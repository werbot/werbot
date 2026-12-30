package oidclogin

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"sync/atomic"

	"github.com/werbot/werbot/internal/identity/oauth"
)

// maxAnswer is the most of an IdP answer read for the check, as much as
// golang.org/x/oauth2 and zitadel/oidc read of one.
const maxAnswer = 1 << 20

var errUnusableAnswer = errors.New("idp answer is not a JSON object or its id token claims are not")

// idTokenGuard refuses, before rp reads it, a successful IdP answer that
// zitadel/oidc would decode into a nil pointer: a JSON answer that is not
// an object (userinfo, token) or a token answer whose id_token claims are
// not a JSON object (oauth.NonObjectClaims). The login and the recheck then
// fail like on any unusable IdP answer. It also notes whether the discovery
// answer advertises the iss parameter (checkIss).
type idTokenGuard struct {
	next        http.RoundTripper
	issRequired atomic.Bool
}

// guardIDTokens is a copy of c whose transport is the returned idTokenGuard.
func guardIDTokens(c *http.Client) (*http.Client, *idTokenGuard) {
	g := *c
	next := g.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	guard := &idTokenGuard{next: next}
	g.Transport = guard
	return &g, guard
}

func (g *idTokenGuard) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := g.next.RoundTrip(r)
	if err != nil || res.StatusCode/100 != 2 {
		return res, err
	}
	head, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if err == nil && unusableAnswer(res.Header.Get("Content-Type"), head) {
		err = errUnusableAnswer
	}
	if err != nil {
		_ = res.Body.Close()
		return nil, err
	}
	if advertisesIss(head) {
		g.issRequired.Store(true)
	}
	res.Body = readCloser{io.MultiReader(bytes.NewReader(head), res.Body), res.Body}
	return res, nil
}

// unusableAnswer: body is JSON but not an object, or an id_token in it has
// non-object claims, read both ways token answers are read whatever the
// Content-Type says: as a JSON object by its exact "id_token" key (zitadel/oidc
// refresh calls always, golang.org/x/oauth2 for JSON media) and, for form and
// text/plain media, as a query string (golang.org/x/oauth2).
func unusableAnswer(contentType string, body []byte) bool {
	if oauth.NonObjectJSON(body) || oauth.NonObjectClaims(jsonIDToken(body)) {
		return true
	}
	media, _, _ := mime.ParseMediaType(contentType)
	if media != "application/x-www-form-urlencoded" && media != "text/plain" {
		return false
	}
	vals, err := url.ParseQuery(string(body))
	return err == nil && oauth.NonObjectClaims(vals.Get("id_token"))
}

// jsonIDToken is the string at the exact key "id_token" of a JSON object
// body, as Token.Extra reads it; "" otherwise.
func jsonIDToken(body []byte) string {
	var answer map[string]any
	_ = json.Unmarshal(body, &answer)
	idToken, _ := answer["id_token"].(string)
	return idToken
}

// readCloser reads the peeked head, then the rest, and closes the original body.
type readCloser struct {
	io.Reader
	io.Closer
}
