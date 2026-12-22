package httpsfront

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/werbot/werbot/internal/platform/nextpath"
)

// serveWerbot answers the service namespace; it never reaches the app. A bearer
// route has nothing there: all of it works with the cookies such a route ignores.
func (f *Front) serveWerbot(w http.ResponseWriter, r *http.Request, sub string, rt Route, st *certState) {
	if rt.Bearer {
		http.NotFound(w, r)
		return
	}
	get := []string{http.MethodGet, http.MethodHead}
	switch sub {
	case "login":
		if allowMethod(w, r, get...) {
			f.login(w, r, rt, st)
		}
	case "callback":
		if allowMethod(w, r, get...) {
			f.callback(w, r, rt)
		}
	case "logout":
		if allowMethod(w, r, append(get, http.MethodPost)...) {
			f.logout(w, r, rt, st)
		}
	default:
		http.NotFound(w, r)
	}
}

// allowMethod answers 405 unless r uses one of methods.
func allowMethod(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	if slices.Contains(methods, r.Method) {
		return true
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	http.Error(w, "werbot: method not allowed", http.StatusMethodNotAllowed)
	return false
}

// werbotCookie is a Werbot cookie of this host; maxAge < 0 deletes it.
func werbotCookie(name, value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: maxAge, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode}
}

// login binds a new state to the browser and sends it to Werbot to open the
// application.
func (f *Front) login(w http.ResponseWriter, r *http.Request, rt Route, st *certState) {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails
	state := base64.RawURLEncoding.EncodeToString(b)
	http.SetCookie(w, werbotCookie(StateCookie, state, int(StateTTL/time.Second)))
	q := url.Values{"state": {state}, "next": {nextpath.Safe(r.URL.Query().Get("next"))}}
	http.Redirect(w, r, st.webURL+"/apps/"+rt.ResourceID.String()+"/open?"+q.Encode(), http.StatusFound)
}

// callback redeems the login code with the state of this browser and sets
// the app session cookie. Without a state cookie the code is not sent.
func (f *Front) callback(w http.ResponseWriter, r *http.Request, rt Route) {
	sc, err := r.Cookie(StateCookie)
	if err != nil || !validState(sc.Value) {
		loginExpired(w)
		return
	}
	ip := clientIP(r)
	if !f.fails.take(ip, f.now()) {
		tooMany(w)
		return
	}
	q := r.URL.Query()
	token, expires, err := f.ctl.RedeemAppCode(r.Context(), Redeem{Code: q.Get("code"), State: sc.Value, ResourceID: rt.ResourceID, ClientIP: ip})
	f.fails.done(ip, f.now(), err != nil && !errors.Is(err, ErrNotReady))
	maxAge := int(expires.Sub(f.now()) / time.Second)
	if errors.Is(err, ErrNotReady) {
		http.Error(w, ErrNotReady.Error(), http.StatusServiceUnavailable)
		return
	}
	if err != nil || token == "" || maxAge <= 0 {
		loginExpired(w)
		return
	}
	http.SetCookie(w, werbotCookie(CookieName, token, maxAge))
	http.SetCookie(w, werbotCookie(StateCookie, "", -1))
	http.Redirect(w, r, nextpath.Safe(q.Get("next")), http.StatusSeeOther) //nolint:gosec // nextpath.Safe keeps a path of this origin only
}

// validState reports whether s has the form login gives a state.
func validState(s string) bool {
	b, err := base64.RawURLEncoding.DecodeString(s)
	return err == nil && len(b) == 32
}

func loginExpired(w http.ResponseWriter) {
	http.Error(w, "werbot: login expired, open the application from Werbot again", http.StatusForbidden)
}

// logout revokes the app session of the cookie on the server, ends its live
// session on this instance, deletes the cookie and returns to Werbot; it
// opens no session. A revoke that does not reach the server answers 503 and
// keeps the cookie, so the browser can log out again.
func (f *Front) logout(w http.ResponseWriter, r *http.Request, rt Route, st *certState) {
	if c, err := r.Cookie(CookieName); err == nil && c.Value != "" {
		hash := sha256.Sum256([]byte(c.Value))
		if _, err := f.ctl.RevokeAppSession(r.Context(), hash); err != nil {
			http.Error(w, ErrNotReady.Error(), http.StatusServiceUnavailable)
			return
		}
		f.endLive(r.Context(), rt, hash, ErrLogout)
	}
	http.SetCookie(w, werbotCookie(CookieName, "", -1))
	http.Redirect(w, r, st.webURL+"/", http.StatusSeeOther)
}
