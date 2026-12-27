package oidclogin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

func TestOIDCLoginAppliesMapping(t *testing.T) {
	s := newStand(t)
	ctx := context.Background()
	bob := s.bob()
	ops := dbtest.Team(t, s.pool, s.org)
	s.idp.Mapping = []identity.ClaimMapping{{Claim: "groups", Regex: "ops", TeamID: &ops}, {Claim: "groups", Regex: "ops", Role: "admin"}}
	_, err := s.store.Update(ctx, s.admin, s.idp)
	require.NoError(t, err)
	s.op.SetUser("sub-bob", map[string]any{"email": "bob@example.com", "email_verified": true, "groups": []string{"ops"}})

	res := s.login("/oauth/authorize?x=1", nil)
	require.Equal(t, http.StatusFound, res.StatusCode)
	assert.Equal(t, "/oauth/authorize?x=1", res.Location)
	p, ok := s.session(res)
	require.True(t, ok)
	assert.Equal(t, bob, p.UserID)
	assert.Equal(t, principal.RoleAdmin, p.Role)
	teams, err := s.svc.UserTeams(ctx, s.org, bob)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{ops}, teams)
}

func TestRefreshTokenSealed(t *testing.T) {
	s := newStand(t)
	s.bob()
	s.op.SetUser("sub-bob", map[string]any{"email": "bob@example.com", "email_verified": true})
	_, ok := s.session(s.login("/", nil))
	require.True(t, ok)

	var sealed []byte
	var keyID string
	require.NoError(t, s.pool.QueryRow(context.Background(),
		"SELECT refresh_ciphertext, key_id FROM user_idp_link WHERE subject = 'sub-bob'").Scan(&sealed, &keyID))
	assert.True(t, strings.HasPrefix(keyID, orgkey.KeyIDPrefix), keyID)
	refresh, err := s.keys.Open(context.Background(), s.org, sealed, keyID)
	require.NoError(t, err)
	require.NotEmpty(t, refresh)
	assert.False(t, bytes.Contains(sealed, refresh), "the refresh token is stored sealed")
}

func TestCallbackUnverifiedEmailDoesNotLink(t *testing.T) {
	s := newStand(t)
	s.bob()
	s.op.SetUser("sub-bob", map[string]any{"email": "bob@example.com", "email_verified": false})

	res := s.login("/", nil)
	assert.Equal(t, http.StatusFound, res.StatusCode)
	assert.Equal(t, loginFailed, res.Location)
	_, ok := s.session(res)
	assert.False(t, ok, "no session")
	var links int
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT count(*) FROM user_idp_link").Scan(&links))
	assert.Zero(t, links)
}

func TestOIDCPKCEAndState(t *testing.T) {
	s := newStand(t)
	s.bob()
	s.op.SetUser("sub-bob", map[string]any{"email": "bob@example.com", "email_verified": true})

	res := s.login("/", func(cb *url.URL) {
		q := cb.Query()
		q.Set("state", s.idp.ID.String()+".other")
		cb.RawQuery = q.Encode()
	})
	assert.Equal(t, "S256", s.op.ChallengeMethod())
	assert.Equal(t, http.StatusBadRequest, res.StatusCode, "a state that is not the browser's")
	_, ok := s.session(res)
	assert.False(t, ok)

	res = s.get(s.browser(), s.srv.URL+"/api/oidc/callback?code=x&state="+s.idp.ID.String()+".x")
	assert.Equal(t, http.StatusBadRequest, res.StatusCode, "no state cookie")
}

func TestOIDCNonceMismatch(t *testing.T) {
	s := newStand(t)
	s.bob()
	s.op.SetUser("sub-bob", map[string]any{"email": "bob@example.com", "email_verified": true})
	for _, nonce := range []string{"other", ""} { // another nonce, or none in the ID token
		s.op.SetNonce(nonce)
		res := s.login("/", nil)
		assert.Equal(t, http.StatusBadRequest, res.StatusCode, "%q", nonce)
		_, ok := s.session(res)
		assert.False(t, ok, "%q", nonce)
	}
}

func TestOIDCDisabledIdP(t *testing.T) {
	s := newStand(t)
	ctx := context.Background()
	s.bob()
	s.op.SetUser("sub-bob", map[string]any{"email": "bob@example.com", "email_verified": true})

	res := s.login("/", func(*url.URL) {
		s.idp.Enabled = false
		_, err := s.store.Update(ctx, s.admin, s.idp)
		require.NoError(t, err)
	})
	assert.Equal(t, loginFailed, res.Location, "disabled between start and callback")
	_, ok := s.session(res)
	assert.False(t, ok)

	res = s.get(s.browser(), s.srv.URL+"/api/oidc/"+s.idp.ID.String()+"/start")
	assert.Equal(t, http.StatusNotFound, res.StatusCode)
	res = s.get(s.browser(), s.srv.URL+"/api/oidc/"+uuid.NewString()+"/start")
	assert.Equal(t, http.StatusNotFound, res.StatusCode, "unknown IdP")
}

func TestCallbackRejectsExternalNext(t *testing.T) {
	s := newStand(t)
	s.bob()
	s.op.SetUser("sub-bob", map[string]any{"email": "bob@example.com", "email_verified": true})

	for _, next := range []string{"//evil.test/x", "https://evil.test", "/\\evil.test"} {
		res := s.login(next, nil)
		assert.Equal(t, "/", res.Location, next)
		_, ok := s.session(res)
		assert.True(t, ok, next)
	}
}

func TestOIDCIdPDownRefusesLogin(t *testing.T) {
	s := newStand(t)
	s.bob()
	s.op.SetUser("sub-bob", map[string]any{"email": "bob@example.com", "email_verified": true})
	first, ok := s.session(s.login("/", nil))
	require.True(t, ok)

	s.op.SetDown(true)
	res := s.get(s.browser(), s.srv.URL+"/api/oidc/"+s.idp.ID.String()+"/start")
	assert.Equal(t, http.StatusFound, res.StatusCode)
	assert.Equal(t, loginFailed, res.Location)
	var sessions int
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT count(*) FROM user_session WHERE id = $1", first.SessionID).Scan(&sessions))
	assert.Equal(t, 1, sessions, "an unreachable IdP revokes nothing")
}

// The auth.login data of an OIDC login is the one of stage 14: the role is
// listed only when the mapping changed it.
func TestOIDCParityAuditData(t *testing.T) {
	s := newStand(t)
	s.bob()
	s.op.SetUser("sub-bob", map[string]any{"email": "bob@example.com", "email_verified": true, "groups": []string{"ops"}})
	lastData := func() string {
		var data string
		require.NoError(t, s.pool.QueryRow(context.Background(),
			"SELECT data::text FROM audit_event WHERE action = 'auth.login' ORDER BY created_at DESC LIMIT 1").Scan(&data))
		return data
	}

	_, ok := s.session(s.login("/", nil))
	require.True(t, ok)
	assert.JSONEq(t, `{"idp_id": "`+s.idp.ID.String()+`", "method": "oidc"}`, lastData())

	s.idp.Mapping = []identity.ClaimMapping{{Claim: "groups", Regex: "ops", Role: "admin"}}
	_, err := s.store.Update(context.Background(), s.admin, s.idp)
	require.NoError(t, err)
	_, ok = s.session(s.login("/", nil))
	require.True(t, ok)
	assert.JSONEq(t, `{"idp_id": "`+s.idp.ID.String()+`", "method": "oidc", "role": "admin"}`, lastData())
}

// TestOIDCBusySignIn: when others hold up the sign-in the login page says so, not that the
// identity provider refused it.
func TestOIDCBusySignIn(t *testing.T) {
	s := newStand(t)
	bob := s.bob()
	s.op.SetUser("sub-bob", map[string]any{"email": "bob@example.com", "email_verified": true})
	tx, err := s.pool.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // a no-op after the one below
	_, err = tx.Exec(t.Context(), "SELECT FROM membership WHERE user_id = $1 FOR UPDATE", bob)
	require.NoError(t, err)
	assert.Equal(t, "/login?error=busy", s.login("/", nil).Location)
	require.NoError(t, tx.Rollback(t.Context()))
	_, ok := s.session(s.login("/", nil))
	assert.True(t, ok, "control: later")
}

// free is a source of plans in which every organization is on the plan Free.
type free struct{}

func (free) Plan(context.Context, uuid.UUID) (sdk.Plan, error) {
	return sdk.Plan{Name: "free", State: sdk.PlanFree}, nil
}

// TestOIDCDomain: in a cloud the login page tells a new person that the domain is not verified,
// the same whether or not the address has an account. Elsewhere, also with a source of plans,
// the person gets an account.
func TestOIDCDomain(t *testing.T) {
	s := newStand(t)
	require.NoError(t, s.plans.SetSource(free{}))
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := s.pool.Exec(t.Context(), query, args...)
		require.NoError(t, err)
	}
	exec("UPDATE idp_oidc SET allow_signup = true")
	other := dbtest.Org(t, s.pool)
	exec("UPDATE users SET email = 'olga@out.example.test', email_verified_at = now() WHERE id = $1", dbtest.User(t, s.pool, other, principal.RoleMember))
	enter := func(email string) reply {
		s.op.SetUser("sub-"+email, map[string]any{"email": email, "email_verified": true})
		return s.login("/", nil)
	}
	_, ok := s.session(enter("first@out.example.test"))
	require.True(t, ok, "not a cloud")

	s.limit.SetCloud(func() bool { return true })
	for _, email := range []string{"free@out.example.test", "olga@out.example.test"} {
		assert.Equal(t, "/login?error=domain", enter(email).Location, email)
	}
	_, ok = s.session(enter("first@out.example.test"))
	assert.True(t, ok, "a member")
	exec("INSERT INTO org_domain (org_id, domain, token, verified_at) VALUES ($1, 'out.example.test', repeat('x', 43), now())", s.org)
	_, ok = s.session(enter("free@out.example.test"))
	assert.True(t, ok, "the domain is verified")
}

// A refresh token Link cannot seal is logged as step seal.
func TestFailStepSeal(t *testing.T) {
	assert.Equal(t, "seal", failStep(fmt.Errorf("login: %w", fmt.Errorf("%w: %w", errSeal, errors.New("box")))))
	assert.Equal(t, "login", failStep(errors.New("db down")))
}
