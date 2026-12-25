package session

import (
	"crypto/sha256"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/werbot/werbot/internal/connector/site" // registers the site type (kind http)
	_ "github.com/werbot/werbot/internal/connector/ssh"  // registers a type without kind http
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// appEnv is a seeded organization whose pool GatewayID has the apps domain
// apps.example.test, a site resource "grafana" in it and a browser session
// of MemberID.
type appEnv struct {
	pool        *pgxpool.Pool
	sys         *pgxpool.Pool // werbot_system: test SQL
	svc         *Service
	f           dbtest.Fixture
	site        uuid.UUID
	userSession uuid.UUID
}

// newAppEnv builds an appEnv. The fixtures the domain cannot create yet
// (apps domain: T5; browser and CLI sessions: identity) are inserted here.
func newAppEnv(t *testing.T) appEnv {
	t.Helper()
	pool, _ := dbtest.New(t)
	e := appEnv{pool: pool, sys: dbtest.SystemPool(t, pool), svc: New(pool), f: dbtest.Seed(t, pool)}
	e.site = e.siteResource(t, "grafana", "")
	e.exec(t, "UPDATE gateway SET apps_domain = 'apps.example.test' WHERE id = $1", e.f.GatewayID)
	e.userSession = e.scalarID(t, `INSERT INTO user_session (token_hash, user_id, org_id, expires_at)
		VALUES (sha256(gen_random_uuid()::text::bytea), $1, $2, now() + interval '1 day') RETURNING id`, e.f.MemberID, e.f.OrgID)
	return e
}

// siteResource inserts a site resource named name in pool GatewayID, with
// slug when set.
func (e appEnv) siteResource(t *testing.T, name, slug string) uuid.UUID {
	t.Helper()
	cfg := `{"upstream": "http://upstream.example.test:8080"}`
	if slug != "" {
		cfg = `{"upstream": "http://upstream.example.test:8080", "slug": "` + slug + `"}`
	}
	return e.scalarID(t, `INSERT INTO resource (org_id, name, type, category, gateway_id, config)
		VALUES ($1, $2, 'site', 'applications', $3, $4) RETURNING id`, e.f.OrgID, name, e.f.GatewayID, cfg)
}

// cliSession inserts a live CLI session of userID.
func (e appEnv) cliSession(t *testing.T, userID uuid.UUID) uuid.UUID {
	t.Helper()
	return e.scalarID(t, `INSERT INTO cli_session (org_id, user_id, client_id, refresh_hash, expires_at, absolute_expires_at)
		VALUES ($1, $2, 'werbot-cli', sha256(gen_random_uuid()::text::bytea), now() + interval '1 hour', now() + interval '1 day') RETURNING id`,
		e.f.OrgID, userID)
}

func (e appEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := e.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

// ddl is exec as werbot_owner.
func (e appEnv) ddl(t *testing.T, sql string) {
	t.Helper()
	_, err := dbtest.OwnerPool(t, e.pool).Exec(t.Context(), sql)
	require.NoError(t, err)
}

func (e appEnv) scalarID(t *testing.T, sql string, args ...any) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, e.sys.QueryRow(t.Context(), sql, args...).Scan(&id))
	return id
}

func (e appEnv) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, e.sys.QueryRow(t.Context(), sql, args...).Scan(&n))
	return n
}

// browser is MemberID signed in with a cookie session.
func (e appEnv) browser() principal.Principal {
	p := e.f.Principal(e.f.MemberID)
	p.SessionID, p.AuthMethod = e.userSession, principal.AuthMethodCookie
	return p
}

// testState is a state value as the gateway makes it (43 chars base64url).
const testState = "c3RhdGUtb2YtdGhlLWJyb3dzZXItMDEyMzQ1Njc4OWE"

func sum(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

func TestOpenAppLoginURL(t *testing.T) {
	e := newAppEnv(t)
	got, err := e.svc.OpenApp(t.Context(), e.browser(), OpenAppInput{ResourceID: e.site, Next: "/d/x"})
	require.NoError(t, err)
	assert.Equal(t, "https://grafana.apps.example.test/.werbot/login?next=%2Fd%2Fx", got)

	slugged := e.siteResource(t, "graphs", "metrics")
	got, err = e.svc.OpenApp(t.Context(), e.browser(), OpenAppInput{ResourceID: slugged})
	require.NoError(t, err)
	assert.Equal(t, "https://metrics.apps.example.test/.werbot/login?next=%2F", got, "the slug is the subdomain")

	for _, next := range []string{"", "relative", "//other.example.test/x", `/\other.example.test`, "/a\nb"} {
		got, err := e.svc.OpenApp(t.Context(), e.browser(), OpenAppInput{ResourceID: e.site, Next: next})
		require.NoError(t, err)
		assert.Equal(t, "https://grafana.apps.example.test/.werbot/login?next=%2F", got, next)
	}
	assert.Zero(t, e.count(t, "SELECT count(*) FROM app_login_code"))
	assert.NotContains(t, dbtest.AuditActions(t, e.pool), "app.open")

	_, err = e.svc.OpenApp(t.Context(), e.browser(), OpenAppInput{ResourceID: e.f.ResourceID})
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.EqualError(t, err, "resource is not an application: invalid argument")
	_, err = e.svc.OpenApp(t.Context(), e.browser(), OpenAppInput{ResourceID: uuid.New()})
	require.ErrorIs(t, err, apperr.ErrNotFound)
	other := dbtest.Seed(t, e.pool)
	_, err = e.svc.OpenApp(t.Context(), other.Principal(other.MemberID), OpenAppInput{ResourceID: e.site})
	require.ErrorIs(t, err, apperr.ErrNotFound, "a resource of another organization")
	e.exec(t, "UPDATE gateway SET apps_domain = '' WHERE id = $1", e.f.GatewayID)
	_, err = e.svc.OpenApp(t.Context(), e.browser(), OpenAppInput{ResourceID: e.site})
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.EqualError(t, err, "apps domain is not configured: failed precondition")
}

// openCode opens the site with testState and returns the login code.
func (e appEnv) openCode(t *testing.T) string {
	t.Helper()
	raw, err := e.svc.OpenApp(t.Context(), e.browser(), OpenAppInput{ResourceID: e.site, Next: "/d/x", State: testState})
	require.NoError(t, err)
	u, err := url.Parse(raw)
	require.NoError(t, err)
	require.Equal(t, "https://grafana.apps.example.test/.werbot/callback", u.Scheme+"://"+u.Host+u.Path)
	require.Equal(t, "/d/x", u.Query().Get("next"))
	return u.Query().Get("code")
}

func TestOpenAppCode(t *testing.T) {
	e := newAppEnv(t)
	code := e.openCode(t)
	assert.Len(t, code, 43)
	var stored struct {
		codeHash, stateHash []byte
		userSession         uuid.UUID
		ttl                 float64
	}
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT code_hash, state_hash, user_session_id,
		extract(epoch FROM expires_at - now()) FROM app_login_code`).Scan(&stored.codeHash, &stored.stateHash, &stored.userSession, &stored.ttl))
	assert.Equal(t, sum(code), stored.codeHash)
	assert.Equal(t, sum(testState), stored.stateHash)
	assert.Equal(t, e.userSession, stored.userSession)
	assert.InDelta(t, 60, stored.ttl, 5)
	assert.Zero(t, e.count(t, "SELECT count(*) FROM app_login_code l WHERE strpos(row_to_json(l)::text, $1) > 0 OR strpos(row_to_json(l)::text, $2) > 0",
		code, testState), "a login code or state stored in the clear")

	var data string
	require.NoError(t, e.sys.QueryRow(t.Context(),
		"SELECT data::text FROM audit_event WHERE action = 'app.open' AND actor_user_id = $1", e.f.MemberID).Scan(&data))
	assert.JSONEq(t, `{"resource_id": "`+e.site.String()+`"}`, data)

	before := e.count(t, "SELECT count(*) FROM app_login_code")
	for _, state := range []string{"short", strings.Repeat("a", 42) + "=", strings.Repeat("a", 44)} {
		_, err := e.svc.OpenApp(t.Context(), e.browser(), OpenAppInput{ResourceID: e.site, State: state})
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, state)
		assert.NotContains(t, err.Error(), state)
	}
	bearer := e.browser()
	bearer.SessionID, bearer.AuthMethod, bearer.CLISessionID = uuid.Nil, "", uuid.New()
	_, err := e.svc.OpenApp(t.Context(), bearer, OpenAppInput{ResourceID: e.site, State: testState})
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.Equal(t, before, e.count(t, "SELECT count(*) FROM app_login_code"), "a refused open wrote a code")
}

// redeem redeems code with testState for the site in pool GatewayID.
func (e appEnv) redeem(t *testing.T, code string) (AppSession, string, error) {
	t.Helper()
	return e.svc.RedeemAppCode(t.Context(), e.f.OrgID, e.f.GatewayID, e.site, code, testState)
}

// unspent reports whether the login code is not used.
func (e appEnv) unspent(t *testing.T, code string) bool {
	t.Helper()
	return e.count(t, "SELECT count(*) FROM app_login_code WHERE code_hash = $1 AND used_at IS NULL", sum(code)) == 1
}

func TestRedeemAppCode(t *testing.T) {
	e := newAppEnv(t)
	logs := captureLogs(t)
	code := e.openCode(t)

	// Each mismatch is refused and leaves the code unspent.
	other := e.siteResource(t, "other", "")
	for name, call := range map[string]func() error{
		"another state": func() error {
			_, _, err := e.svc.RedeemAppCode(t.Context(), e.f.OrgID, e.f.GatewayID, e.site, code, strings.Repeat("b", 43))
			return err
		},
		"another resource": func() error {
			_, _, err := e.svc.RedeemAppCode(t.Context(), e.f.OrgID, e.f.GatewayID, other, code, testState)
			return err
		},
		"another pool": func() error {
			_, _, err := e.svc.RedeemAppCode(t.Context(), e.f.OrgID, e.f.OtherGatewayID, e.site, code, testState)
			return err
		},
	} {
		err := call()
		require.ErrorIs(t, err, apperr.ErrPermissionDenied, name)
		assert.True(t, e.unspent(t, code), name)
	}

	s, token, err := e.redeem(t, code)
	require.NoError(t, err)
	assert.Len(t, token, 43)
	assert.Equal(t, AppSession{ID: s.ID, OrgID: e.f.OrgID, UserID: e.f.MemberID, ResourceID: e.site, GatewayID: e.f.GatewayID,
		UserSessionID: &e.userSession, ExpiresAt: s.ExpiresAt}, s)
	assert.WithinDuration(t, time.Now().Add(AppMaxDuration), s.ExpiresAt, time.Minute)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM app_session WHERE id = $1 AND token_hash = $2", s.ID, sum(token)))

	_, _, err = e.redeem(t, code)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "a replay")

	e.svc.apps.codeTTL = time.Second
	late := e.openCode(t)
	time.Sleep(1100 * time.Millisecond)
	_, _, err = e.redeem(t, late)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "an expired code")

	for _, secret := range []string{code, late, token, testState} {
		assert.NotContains(t, err.Error(), secret)
		assert.NotContains(t, logs.String(), secret)
	}
}

func TestRedeemAppCodeConcurrent(t *testing.T) {
	e := newAppEnv(t)
	code := e.openCode(t)
	const n = 8
	wins := make(chan error, n)
	for range n {
		go func() { _, _, err := e.redeem(t, code); wins <- err }()
	}
	ok := 0
	for range n {
		if err := <-wins; err == nil {
			ok++
		} else {
			require.ErrorIs(t, err, apperr.ErrPermissionDenied)
		}
	}
	assert.Equal(t, 1, ok, "exactly one concurrent redeem wins")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM app_session"))
}
