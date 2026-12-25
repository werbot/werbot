package oauth

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// withIss adds iss=issuer (RFC 9207) once to every redirect of
// /oauth/authorize and /oauth/authorize/callback to a client's
// redirect_uri, on success and on error, for every client; a redirect to
// a login page (logins, prefixes) gets none. op answers only in the query
// of the redirect_uri (authRequest.GetResponseMode), so an authorization
// request for anything but a code in the query, whose error would not be a
// query redirect, is a 400 page. withReqInfo has parsed the form.
func withIss(issuer string, logins []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/authorize" && r.URL.Path != "/oauth/authorize/callback" {
			next.ServeHTTP(w, r)
			return
		}
		if !queryCodeResponse(r) {
			http.Error(w, "unsupported response_type or response_mode", http.StatusBadRequest)
			return
		}
		next.ServeHTTP(&issWriter{ResponseWriter: w, issuer: issuer, logins: logins}, r)
	})
}

// queryCodeResponse: an authorization request asks for a code (the only
// response_type; op would answer another in the fragment) in the query
// (response_mode absent or query). The callback carries neither.
func queryCodeResponse(r *http.Request) bool {
	if r.URL.Path != "/oauth/authorize" {
		return true
	}
	rt, m := r.Form["response_type"], r.Form["response_mode"]
	return len(rt) == 1 && rt[0] == "code" && (len(m) == 0 || (len(m) == 1 && m[0] == "query"))
}

// issWriter sets iss on a redirect's Location before the header is written.
type issWriter struct {
	http.ResponseWriter
	issuer string
	logins []string
}

// toLogin reports whether loc is a login page of the web UI.
func (w *issWriter) toLogin(loc string) bool {
	return slices.ContainsFunc(w.logins, func(login string) bool { return strings.HasPrefix(loc, login) })
}

func (w *issWriter) WriteHeader(code int) {
	h := w.Header()
	if loc := h.Get("Location"); code >= 300 && code < 400 && loc != "" && !w.toLogin(loc) {
		if u, err := url.Parse(loc); err == nil {
			q := u.Query()
			q.Set("iss", w.issuer)
			u.RawQuery = q.Encode()
			h.Set("Location", u.String())
		}
	}
	w.ResponseWriter.WriteHeader(code)
}
