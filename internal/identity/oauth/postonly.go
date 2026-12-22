package oauth

import (
	"net/http"
	"slices"
)

// credentialPaths are the endpoints a client brings a secret or a token to.
// op serves them for every method and reads the query as well as the body.
var credentialPaths = []string{"/oauth/token", "/oauth/revoke", "/oauth/introspect", "/oauth/device_authorization"}

// postOnly answers credentialPaths for POST alone, else 405 before the form
// is read: a GET carries the credentials in its URL. No answer of
// /oauth/token may be cached (RFC 6749 §5.1).
func postOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			w.Header().Set("Cache-Control", "no-store")
		}
		if r.Method != http.MethodPost && slices.Contains(credentialPaths, r.URL.Path) {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request")
			return
		}
		next.ServeHTTP(w, r)
	})
}
