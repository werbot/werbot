package sso

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/rate"
	"github.com/werbot/werbot/sdk"
)

func TestSSOCookieAttributes(t *testing.T) {
	for _, tc := range []struct {
		secure   bool
		sameSite http.SameSite
	}{{true, http.SameSiteNoneMode}, {false, http.SameSiteLaxMode}} {
		s := newStand(t, tc.secure, "bob@example.com")
		res := s.start(s.browser(), "/activity/requests")
		require.Equal(t, http.StatusFound, res.StatusCode)
		assert.Equal(t, "https://idp.test/sso", res.Location)
		require.Len(t, res.Cookies, 1)
		c := res.Cookies[0]
		assert.Equal(t, nextCookie, c.Name)
		assert.Equal(t, "/api/sso/", c.Path)
		assert.Equal(t, 600, c.MaxAge)
		assert.True(t, c.HttpOnly)
		assert.Equal(t, tc.secure, c.Secure)
		assert.Equal(t, tc.sameSite, c.SameSite, "secure %t", tc.secure)
		assert.NotContains(t, c.Value, "requests", "signed and encrypted")
		assert.Equal(t, []uuid.UUID{s.idp}, s.conn.begun)
	}
}

func TestSSOCallbackCreatesSession(t *testing.T) {
	s := newStand(t, false, "bob@example.com")
	b := s.browser()
	s.start(b, "/activity/requests")

	res := s.callback(b, "ok")
	assert.Equal(t, http.StatusFound, res.StatusCode)
	assert.Equal(t, "/activity/requests", res.Location)
	p, ok := s.session(res)
	require.True(t, ok)
	assert.Equal(t, s.bob, p.UserID)
	var data string
	require.NoError(t, s.pool.QueryRow(context.Background(),
		"SELECT data::text FROM audit_event WHERE action = 'auth.login' AND actor_user_id = $1", s.bob).Scan(&data))
	assert.JSONEq(t, `{"method":"saml","idp_id":"`+s.idp.String()+`"}`, data)
	i := slices.IndexFunc(res.Cookies, func(c *http.Cookie) bool { return c.Name == nextCookie })
	require.GreaterOrEqual(t, i, 0, "the next cookie is deleted")
	assert.Equal(t, -1, res.Cookies[i].MaxAge, "the next cookie is spent")
}

func TestSSOCallbackKindForced(t *testing.T) {
	s := newStand(t, false, "bob@example.com")
	dbtest.Fixture{}.TOTP(t, s.pool, s.box, s.bob)

	res := s.callback(s.browser(), "ok") // the connector answered kind oidc and a form login
	p, ok := s.session(res)
	require.True(t, ok, "a redirect login asks no Werbot second factor")
	assert.Equal(t, s.bob, p.UserID)
	assert.Equal(t, 1, s.count("SELECT count(*) FROM audit_event WHERE action = 'auth.login' AND data->>'method' = 'saml'"))
	assert.Zero(t, s.count("SELECT count(*) FROM one_time_token WHERE kind = 'mfa_login'"))
}

func TestSSOCallbackErrorRedirect(t *testing.T) {
	s := newStand(t, false, "carol@example.com") // no account, no signup
	sessions := s.count("SELECT count(*) FROM user_session")
	for _, value := range []string{"bad", "ok"} { // refused by the connector; no account
		res := s.callback(s.browser(), value)
		assert.Equal(t, http.StatusFound, res.StatusCode, value)
		assert.Equal(t, loginFailed, res.Location, value)
		_, ok := s.session(res)
		assert.False(t, ok, value)
	}
	assert.Equal(t, sessions, s.count("SELECT count(*) FROM user_session"))
	assert.Zero(t, s.count("SELECT count(*) FROM audit_event WHERE action = 'auth.login'"))
}

// TestSSOBusySignIn: when others hold up the sign-in the login page says so, not that the
// identity provider refused it. The browser has the reason only.
func TestSSOBusySignIn(t *testing.T) {
	s := newStand(t, false, "bob@example.com")
	b := s.browser()
	s.start(b, "/activity/requests")
	tx, err := s.pool.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // a no-op after the one below
	_, err = tx.Exec(t.Context(), "SELECT FROM membership WHERE user_id = $1 FOR UPDATE", s.bob)
	require.NoError(t, err)
	res := s.callback(b, "ok")
	assert.Equal(t, "/login?error=busy", res.Location)
	_, ok := s.session(res)
	assert.False(t, ok)
	require.NoError(t, tx.Rollback(t.Context()))
	assert.Equal(t, "/activity/requests", s.callback(b, "ok").Location, "the next path is kept")
}

func TestSSORejectsExternalNext(t *testing.T) {
	s := newStand(t, false, "bob@example.com")
	for next, want := range map[string]string{"/activity/requests?x=1": "/activity/requests?x=1", "//evil.test/x": "/",
		"https://evil.test": "/", "/\\evil.test": "/"} {
		b := s.browser()
		s.start(b, next)
		res := s.callback(b, "ok")
		assert.Equal(t, want, res.Location, next)
	}
	res := s.callback(s.browser(), "ok")
	assert.Equal(t, "/", res.Location, "no next cookie")
}

func TestSSOCallbackBodyLimit(t *testing.T) {
	s := newStand(t, false, "bob@example.com")
	_, ok := s.session(s.callback(s.browser(), "ok"))
	require.True(t, ok, "control: a small form")
	sessions := s.count("SELECT count(*) FROM user_session")

	res := s.callback(s.browser(), "ok"+strings.Repeat("a", 600<<10))
	assert.Equal(t, loginFailed, res.Location)
	_, ok = s.session(res)
	assert.False(t, ok)
	assert.Equal(t, sessions, s.count("SELECT count(*) FROM user_session"))
}

func TestSSOCallbackLogsNoBody(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	s := newStand(t, false, "carol@example.com")
	b := s.browser()
	s.start(b, "/activity/requests")

	s.callback(b, "marker-form-value") // refused by the connector
	s.conn.finish = func(r *http.Request) (identity.IdPRef, identity.ExternalIdentity, error) {
		_ = r.FormValue("SAMLResponse")
		return s.ref(), identity.ExternalIdentity{Subject: "sub-carol", Email: "carol@example.com", EmailVerified: true}, nil
	}
	s.callback(b, "marker-form-value") // no account
	out := logs.String()
	assert.Contains(t, out, `msg="sso login failed" kind=saml step=finish`)
	assert.Contains(t, out, `msg="sso login failed" kind=saml idp_id=`+s.idp.String()+` step=login`)
	assert.NotContains(t, out, "marker")
	assert.NotContains(t, out, "carol")
	u, _ := url.Parse(s.srv.URL)
	for _, c := range b.Jar.Cookies(u) {
		assert.NotContains(t, out, c.Value)
	}
}

func TestSSORateLimited(t *testing.T) {
	s := newStand(t, false, "bob@example.com")
	dbtest.OneRateWindow(t, s.app)
	res := s.start(s.browser(), "/")
	require.Equal(t, "https://idp.test/sso", res.Location, "control")
	for range identity.LoginPerIP - 2 {
		_, err := rate.Allow(context.Background(), s.app, "login:ip:invalid IP", identity.LoginPerIP, time.Minute)
		require.NoError(t, err)
	}
	require.Equal(t, "https://idp.test/sso", s.start(s.browser(), "/").Location, "the last one within the limit")

	assert.Equal(t, loginFailed, s.start(s.browser(), "/").Location)
	unknown := s.do(s.browser(), mustGet(t, s.srv.URL+"/api/sso/nope/x/start"))
	assert.Equal(t, loginFailed, unknown.Location, "counted before the kind is resolved")
	assert.Equal(t, loginFailed, s.callback(s.browser(), "ok").Location)
	assert.Len(t, s.conn.begun, 2, "the limited start never reaches the connector")
	assert.Zero(t, s.count("SELECT count(*) FROM user_session"))
}

func TestSSOStartAnswers(t *testing.T) {
	s := newStand(t, false, "bob@example.com")
	get := func(path string) reply { t.Helper(); return s.do(s.browser(), mustGet(t, s.srv.URL+path)) }
	start := "/api/sso/saml/" + s.idp.String() + "/start"
	require.Equal(t, http.StatusFound, get(start).StatusCode, "control")
	for _, path := range []string{"/api/sso/nope/" + s.idp.String() + "/start", "/api/sso/saml/x/start"} {
		assert.Equal(t, http.StatusNotFound, get(path).StatusCode, path)
	}
	for _, tc := range []struct {
		err      error
		code     int
		location string
	}{
		{sdk.ErrNotFound, http.StatusNotFound, ""},
		{sdk.ErrNotSupported, http.StatusNotFound, ""},
		{fmt.Errorf("idp: %w", apperr.ErrNotFound), http.StatusNotFound, ""},
		{fmt.Errorf("saml: module detail: %w", apperr.ErrPermissionDenied), http.StatusForbidden, ""},
		{errors.New("saml: signing key"), http.StatusFound, loginFailed},
	} {
		s.conn.beginErr = tc.err
		res := get(start)
		assert.Equal(t, tc.code, res.StatusCode, tc.err.Error())
		assert.Equal(t, tc.location, res.Location, tc.err.Error())
		if tc.code == http.StatusForbidden {
			assert.Equal(t, "feature not licensed\n", res.Body, "a fixed text, never the module's error")
		}
	}
}

func mustGet(t *testing.T, u string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, u, http.NoBody)
	require.NoError(t, err)
	return req
}
