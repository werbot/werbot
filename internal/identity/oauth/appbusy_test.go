package oauth_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestAppApprovalBusy: an approval of an application's login whose membership others hold
// ends as busy in the time of a sign-in. It is not audited, and the request can be approved
// later.
func TestAppApprovalBusy(t *testing.T) {
	s := newLoginStand(t)
	b := dbtest.NewTenant(t, s.pool, "b")
	rows := dbtest.Rows(t, s.pool, b.ID)
	member := cookieAs(s.fx, s.fx.MemberID)
	id := s.start(t, nil)
	free := held(t, s.pool, "SELECT FROM membership WHERE user_id = $1 FOR UPDATE", s.fx.MemberID)
	time.AfterFunc(10*time.Second, free) // so that an approval without a limit of its own ends too
	begin := time.Now()
	redirect, err := s.approve(t, member, id)
	assert.Less(t, time.Since(begin), 6*time.Second)
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "%v", err)
	require.ErrorContains(t, err, "busy, try again later")
	assert.Empty(t, redirect)
	assert.Equal(t, "pending", s.state(t, id))
	assert.Zero(t, s.logins(t))

	free()
	_, err = s.approve(t, member, id)
	require.NoError(t, err, "the same try later")
	assert.Equal(t, 1, s.logins(t))
	assert.Equal(t, rows, dbtest.Rows(t, s.pool, b.ID))
}

// outage is a second replica of the server of s, the one that loses the database.
func (s tokenStand) outage(t *testing.T) (replica tokenStand, o *dbtest.Outage) {
	t.Helper()
	pool, o := dbtest.WithOutage(t, s.app)
	replica = s
	replica.p, replica.srv = s.serveOn(t, pool)
	return replica, o
}

// serveOn is another replica of the server of s, on pool.
func (s tokenStand) serveOn(t *testing.T, pool *pgxpool.Pool) (*oauth.Provider, *httptest.Server) {
	t.Helper()
	keys := appKeys(t, pool)
	users := &tokenUsers{Service: identity.New(pool, &dbtest.Mails{}, identity.Config{WebURL: testWebURL, Box: testBox(t), Keys: keys})}
	p, err := oauth.New(pool, s.keys, users, s.agents, oauth.Config{Issuer: s.srv.URL, WebURL: testWebURL,
		MCPResource: s.resource, Clients: s.doc.resolver(pool), Apps: s.about, AppKeys: keys})
	require.NoError(t, err)
	srv := httptest.NewServer(clientip.Middleware(nil)(p.Handler()))
	t.Cleanup(srv.Close)
	return p, srv
}

// tryToken is post with the Retry-After of the answer.
func (s tokenStand) tryToken(t *testing.T, form url.Values) (r appTokens, retry string) {
	t.Helper()
	res, err := http.PostForm(s.srv.URL+"/oauth/token", form)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	require.NoError(t, json.NewDecoder(res.Body).Decode(&r))
	r.Status = res.StatusCode
	return r, res.Header.Get("Retry-After")
}

// TestAppCodeWithoutDatabase: while the database is busy or away an application gets no
// token and hears to try again, not that its secret or its code is bad, and the same request
// gets the tokens later.
func TestAppCodeWithoutDatabase(t *testing.T) {
	lock := func(table string) func(*testing.T, tokenStand, *dbtest.Outage) {
		return func(t *testing.T, s tokenStand, _ *dbtest.Outage) {
			time.AfterFunc(2*time.Second, held(t, s.pool, "LOCK TABLE "+table+" IN ACCESS EXCLUSIVE MODE"))
		}
	}
	lose := func(sql string, stay bool) func(*testing.T, tokenStand, *dbtest.Outage) {
		return func(_ *testing.T, _ tokenStand, o *dbtest.Outage) { o.Lose(sql, stay) }
	}
	for name, begin := range map[string]func(*testing.T, tokenStand, *dbtest.Outage){
		"code held":              lock("oauth_auth_request"),
		"client held":            lock("oidc_app_client"),
		"key held":               lock("org_key"),
		"away from the start":    lose("BEGIN", true),
		"away from the code":     lose("GetAuthRequestByCode", true),
		"away from the client":   lose("GetAppClientByClientID", true),
		"lost at the client":     lose("GetAppClientByClientID", false),
		"away from the secret":   lose("FROM org_key", true),
		"away from the spending": lose("ConsumeAuthRequest", true),
		"lost at the spending":   lose("ConsumeAuthRequest", false),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTokenStand(t)
			b := dbtest.NewTenant(t, s.pool, "b")
			rows := dbtest.Rows(t, s.pool, b.ID)
			replica, o := s.outage(t)
			code, verifier, id := s.code(t, nil)
			form := s.form(code, verifier)
			begin(t, s, o)
			r, retry := replica.tryToken(t, form)
			requireRefused(t, r, http.StatusServiceUnavailable, "temporarily_unavailable", name)
			assert.Equal(t, "5", retry)
			assert.Equal(t, "code", s.state(t, id), "the code is still good")
			o.Back()
			require.Eventually(t, func() bool {
				r, _ = replica.tryToken(t, form)
				return r.Status == http.StatusOK
			}, 10*time.Second, 200*time.Millisecond, "the same request later")
			assert.NotEmpty(t, r.IDToken)
			assert.Equal(t, rows, dbtest.Rows(t, s.pool, b.ID))
		})
	}
}
