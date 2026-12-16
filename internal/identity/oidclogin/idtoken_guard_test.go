package oidclogin

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nonObjectClaims are ID token claims parts (and userinfo answers) that are
// valid JSON but not an object.
var nonObjectClaims = []string{"null", `["a"]`, `"a"`, "1", "true"}

// tokenMedia are the media types of the fake IdP's token answers: JSON, or
// form-encoded when set.
var tokenMedia = map[string]bool{"json": false, "form": true}

// lockedBuffer is a bytes.Buffer safe for the server's goroutines.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// loginStand is a stand whose IdP answers tokens in media and signs bob in,
// with the server's error log; the control login of bob succeeds.
func loginStand(t *testing.T, form bool) (*stand, *lockedBuffer) {
	t.Helper()
	s := newStand(t)
	serverLog := &lockedBuffer{}
	s.srv.Config.ErrorLog = log.New(serverLog, "", 0)
	if form {
		s.op.SetFormTokens()
	}
	s.bob()
	s.op.SetUser("sub-bob", map[string]any{"email": "bob@example.com", "email_verified": true})
	_, ok := s.session(s.login("/", nil))
	require.True(t, ok, "control: the IdP's regular answers sign bob in")
	return s, serverLog
}

// TestOIDCLoginRefusesNonObjectIDToken: an IdP whose ID token claims are
// not a JSON object, in a JSON or a form-encoded token answer, gets the
// login refused (400, no session) and the callback never panics.
func TestOIDCLoginRefusesNonObjectIDToken(t *testing.T) {
	for media, form := range tokenMedia {
		s, serverLog := loginStand(t, form)
		for _, claims := range nonObjectClaims {
			s.op.SetIDTokenClaims(claims)
			res := s.login("/", nil)
			assert.Equal(t, http.StatusBadRequest, res.StatusCode, "%s %s", media, claims)
			_, ok := s.session(res)
			assert.False(t, ok, "%s %s", media, claims)
		}
		assert.NotContains(t, serverLog.String(), "panic", media)
	}
}

// TestOIDCLoginRefusesNonObjectUserinfo: a userinfo answer that is not a
// JSON object fails the login like any unusable userinfo answer (back to
// the login page with the error, no session) and the callback never panics.
func TestOIDCLoginRefusesNonObjectUserinfo(t *testing.T) {
	s, serverLog := loginStand(t, false)
	for _, info := range nonObjectClaims {
		s.op.SetUserinfo(info)
		res := s.login("/", nil)
		assert.Equal(t, http.StatusFound, res.StatusCode, info)
		assert.Equal(t, loginFailed, res.Location, info)
		_, ok := s.session(res)
		assert.False(t, ok, info)
	}
	assert.NotContains(t, serverLog.String(), "panic")
}

// TestRecheckNonObjectIDTokenKeepsSessions: a refresh answered, as JSON or
// form-encoded, with an ID token whose claims are not a JSON object is an
// unusable answer, as an unreachable IdP: no panic, sessions and the stored
// refresh token kept.
func TestRecheckNonObjectIDTokenKeepsSessions(t *testing.T) {
	for media, form := range tokenMedia {
		for _, claims := range nonObjectClaims {
			s := newStand(t)
			if form {
				s.op.SetFormTokens()
			}
			bob := s.linked(2 * time.Hour)
			before, _ := s.linkState()
			s.op.SetIDTokenClaims(claims)
			assert.NotPanics(t, func() {
				assert.NoError(t, Recheck(context.Background(), s.store, s.svc, s.cfg), "%s %s", media, claims)
			}, "%s %s", media, claims)
			cookies, reason := s.sessions(bob)
			assert.Equal(t, 1, cookies, "%s %s", media, claims)
			assert.Empty(t, reason, "%s %s", media, claims)
			after, _ := s.linkState()
			assert.Equal(t, before, after, "%s %s", media, claims)
		}
	}
}

// TestNonObjectIDTokenBehindCaseVariantKey: a JSON token answer whose
// "id_token" has non-object claims is refused even when a member whose name
// differs only in case follows it (rp reads the exact key): the login is
// refused without a panic and the recheck keeps the sessions.
func TestNonObjectIDTokenBehindCaseVariantKey(t *testing.T) {
	s, serverLog := loginStand(t, false)
	s.op.SetIDTokenClaims("null")
	s.op.AddTokenField("ID_TOKEN", "x")
	res := s.login("/", nil)
	assert.Equal(t, http.StatusBadRequest, res.StatusCode)
	_, ok := s.session(res)
	assert.False(t, ok)
	assert.NotContains(t, serverLog.String(), "panic")

	r := newStand(t)
	bob := r.linked(2 * time.Hour)
	r.op.SetIDTokenClaims("null")
	r.op.AddTokenField("Id_Token", "x")
	assert.NotPanics(t, func() { assert.NoError(t, Recheck(context.Background(), r.store, r.svc, r.cfg)) })
	cookies, reason := r.sessions(bob)
	assert.Equal(t, 1, cookies)
	assert.Empty(t, reason)
}

// TestNonObjectIDTokenInJSONUnderFormType: a JSON token answer sent with a
// form Content-Type whose id_token has non-object claims is refused (the
// refresh call reads JSON whatever the Content-Type): the login gives no
// session and never panics, the recheck keeps the sessions.
func TestNonObjectIDTokenInJSONUnderFormType(t *testing.T) {
	s, serverLog := loginStand(t, false)
	s.op.SetJSONTokenContentType("application/x-www-form-urlencoded")
	s.op.SetIDTokenClaims("null")
	_, ok := s.session(s.login("/", nil))
	assert.False(t, ok)
	assert.NotContains(t, serverLog.String(), "panic")

	r := newStand(t)
	bob := r.linked(2 * time.Hour)
	r.op.SetJSONTokenContentType("application/x-www-form-urlencoded")
	r.op.SetIDTokenClaims("null")
	assert.NotPanics(t, func() { assert.NoError(t, Recheck(context.Background(), r.store, r.svc, r.cfg)) })
	cookies, reason := r.sessions(bob)
	assert.Equal(t, 1, cookies)
	assert.Empty(t, reason)
}
