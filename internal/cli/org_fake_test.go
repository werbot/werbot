package cli

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// loginFake adds the OAuth endpoints of a login to the harness server. The
// browser it plays approves, or answers access_denied, and the session it
// opens belongs to the organization named by werbot_org.
type loginFake struct {
	h *harness

	mu      sync.Mutex
	queries []url.Values // authorize requests
	revoked []string     // revoked refresh tokens
	deny    bool         // the browser refuses the consent
	devices []url.Values // device authorization requests
}

func newLoginFake(t *testing.T, h *harness) *loginFake {
	t.Helper()
	f := &loginFake{h: h}
	h.mux.HandleFunc("/oauth/authorize", f.authorize)
	h.mux.HandleFunc("/oauth/device_authorization", f.deviceAuthorization)
	h.mux.HandleFunc("/oauth/revoke", f.revoke)
	h.token = f.token
	h.env.OpenBrowser = func(u string) error {
		res, err := http.Get(u) //nolint:gosec,noctx // test URL
		if err != nil {
			return err
		}
		return res.Body.Close()
	}
	return f
}

func (f *loginFake) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f.mu.Lock()
	f.queries = append(f.queries, q)
	deny := f.deny
	f.mu.Unlock()
	answer := url.Values{"state": {q.Get("state")}, "code": {"code-1"}}
	if deny {
		answer = url.Values{"state": {q.Get("state")}, "error": {"access_denied"}}
	} else {
		f.open(q.Get("werbot_org"))
	}
	http.Redirect(w, r, q.Get("redirect_uri")+"?"+answer.Encode(), http.StatusFound) //nolint:gosec // test AS redirects to the loopback listener under test
}

// open makes the session of the next token belong to the organization the hint names, by id or by name in any case.
func (f *loginFake) open(hint string) {
	for _, o := range f.h.orgs.GetOrganizations() {
		if o.GetId() == hint || strings.EqualFold(o.GetName(), hint) {
			f.h.session.Store(&werbotv1.GetSessionResponse{
				User: &werbotv1.User{Id: uuid.NewString(), Login: "alice"}, Organization: &werbotv1.Organization{Id: o.GetId(), Name: o.GetName()},
			})
		}
	}
}

// deviceAuthorization answers at once; the first poll of the token endpoint succeeds.
func (f *loginFake) deviceAuthorization(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f.mu.Lock()
	f.devices = append(f.devices, r.PostForm)
	f.mu.Unlock()
	f.open(r.PostForm.Get("werbot_org"))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"device_code": "dev-1", "user_code": "BCDF-GHJK", "expires_in": 600, "interval": 1,
		"verification_uri": f.h.srv.URL + "/device", "verification_uri_complete": f.h.srv.URL + "/device?user_code=BCDF-GHJK",
	})
}

func (f *loginFake) token(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "access-new", "refresh_token": "refresh-new", "expires_in": 600, "token_type": "Bearer"})
}

func (f *loginFake) revoke(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f.mu.Lock()
	f.revoked = append(f.revoked, r.PostForm.Get("token"))
	f.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// authorized is how many authorize requests came in.
func (f *loginFake) authorized() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.queries)
}

// hint is werbot_org of the last authorize request.
func (f *loginFake) hint(t *testing.T) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	require.NotEmpty(t, f.queries)
	return f.queries[len(f.queries)-1].Get("werbot_org")
}
