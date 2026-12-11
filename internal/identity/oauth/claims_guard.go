package oauth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
)

// tokenParams are the /oauth/ request parameters op verifies as JWTs.
var tokenParams = []string{"access_token", "token", "subject_token", "actor_token", "id_token_hint"}

// NonObjectClaims reports whether raw is a compact JWT whose claims part is
// JSON but not an object. zitadel/oidc verifiers read the claims of such a
// token before they check its signature and fail on them, so every token
// goes through this check before zitadel/oidc sees it.
func NonObjectClaims(raw string) bool {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	return err == nil && NonObjectJSON(payload)
}

// NonObjectJSON reports whether b is valid JSON but not an object: what
// zitadel/oidc decodes into a nil pointer and then dereferences.
func NonObjectJSON(b []byte) bool {
	return json.Valid(b) && bytes.TrimLeft(b, " \t\r\n")[0] != '{'
}

// refuseNonObjectClaims answers, before op, a request whose bearer token or
// token parameter (tokenParams) has non-object claims: 401 invalid_token
// with WWW-Authenticate on /oauth/userinfo (RFC 6750 §3.1), else 400
// invalid_request. The form is parsed by withReqInfo.
func refuseNonObjectClaims(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case !slices.ContainsFunc(requestTokens(r), NonObjectClaims):
			next.ServeHTTP(w, r)
		case r.URL.Path == "/oauth/userinfo":
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			writeError(w, http.StatusUnauthorized, "invalid_token")
		default:
			writeError(w, http.StatusBadRequest, "invalid_request")
		}
	})
}

// requestTokens are the Authorization credential and the token parameters of r.
func requestTokens(r *http.Request) []string {
	_, credential, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	tokens := []string{strings.TrimSpace(credential)}
	for _, p := range tokenParams {
		tokens = append(tokens, r.Form[p]...)
	}
	return tokens
}
