package session

import (
	"bytes"
	"crypto/sha256"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// logBuffer collects slog.Default output for the test.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// captureLogs sends slog.Default to a buffer until the test ends.
func captureLogs(t *testing.T) *logBuffer {
	t.Helper()
	logs, prev := &logBuffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return logs
}

// tokenHash is the hash of an access token the gateway got as Werbot-Token.
func tokenHash(token string) [32]byte { return sha256.Sum256([]byte(token)) }

func TestRedeemAppToken(t *testing.T) {
	e := newAppEnv(t)
	cli := e.cliSession(t, e.f.MemberID)
	sub := TokenSubject{UserID: e.f.MemberID, CLISessionID: cli, Expiry: time.Now().Add(10 * time.Minute)}
	h := tokenHash("access-token-1")

	s, err := e.svc.RedeemAppToken(t.Context(), e.f.OrgID, e.f.GatewayID, e.site, h, sub)
	require.NoError(t, err)
	assert.Equal(t, &cli, s.CLISessionID)
	assert.Nil(t, s.UserSessionID)
	assert.False(t, s.ExpiresAt.After(sub.Expiry), "the app session outlives the token")
	assert.WithinDuration(t, sub.Expiry, s.ExpiresAt, time.Second)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM app_session WHERE token_hash = $1", h[:]))

	again, err := e.svc.RedeemAppToken(t.Context(), e.f.OrgID, e.f.GatewayID, e.site, h, sub)
	require.NoError(t, err)
	assert.Equal(t, s.ID, again.ID, "the same token reuses its app session")

	other := e.siteResource(t, "other", "")
	for name, call := range map[string]func() error{
		"another resource": func() error {
			_, err := e.svc.RedeemAppToken(t.Context(), e.f.OrgID, e.f.GatewayID, other, h, sub)
			return err
		},
		"another pool": func() error {
			_, err := e.svc.RedeemAppToken(t.Context(), e.f.OrgID, e.f.OtherGatewayID, e.site, h, sub)
			return err
		},
		"another user's CLI": func() error {
			s := sub
			s.UserID = e.f.OtherMemberID
			_, err := e.svc.RedeemAppToken(t.Context(), e.f.OrgID, e.f.GatewayID, e.site, tokenHash("t2"), s)
			return err
		},
		"no CLI session": func() error {
			s := sub
			s.CLISessionID = uuid.Nil
			_, err := e.svc.RedeemAppToken(t.Context(), e.f.OrgID, e.f.GatewayID, e.site, tokenHash("t3"), s)
			return err
		},
	} {
		require.ErrorIs(t, call(), apperr.ErrPermissionDenied, name)
	}
	require.NoError(t, e.svc.End(t.Context(), e.f.OrgID, e.f.InstanceID, e.appSessionOf(t, s), "logout", nil, nil))
	_, err = e.svc.RedeemAppToken(t.Context(), e.f.OrgID, e.f.GatewayID, e.site, h, sub)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "a revoked app session is not reused")
	e.exec(t, "UPDATE cli_session SET revoked_at = now() WHERE id = $1", cli)
	_, err = e.svc.RedeemAppToken(t.Context(), e.f.OrgID, e.f.GatewayID, e.site, tokenHash("t4"), sub)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "a revoked CLI session")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM app_session"))
}

// lastSeen is the last_seen_at of app session id.
func (e appEnv) lastSeen(t *testing.T, id uuid.UUID) time.Time {
	t.Helper()
	var at time.Time
	require.NoError(t, e.pool.QueryRow(t.Context(), "SELECT last_seen_at FROM app_session WHERE id = $1", id).Scan(&at))
	return at
}

// login opens and redeems a code: an app session and the hash of its token.
func (e appEnv) login(t *testing.T) (AppSession, [32]byte) {
	t.Helper()
	s, token, err := e.redeem(t, e.openCode(t))
	require.NoError(t, err)
	return s, tokenHash(token)
}

func TestCheckAppSession(t *testing.T) {
	e := newAppEnv(t)
	s, h := e.login(t)
	seen := e.lastSeen(t, s.ID)
	got, err := e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, h)
	require.NoError(t, err)
	assert.Equal(t, s, got)
	assert.True(t, e.lastSeen(t, s.ID).After(seen), "last_seen_at was not updated")

	_, err = e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.OtherGatewayID, h)
	require.ErrorIs(t, err, apperr.ErrNotFound, "another pool")
	_, err = e.svc.CheckAppSession(t.Context(), dbtest.Seed(t, e.pool).OrgID, e.f.GatewayID, h)
	require.ErrorIs(t, err, apperr.ErrNotFound, "another organization")
	_, err = e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, tokenHash("unknown"))
	require.ErrorIs(t, err, apperr.ErrNotFound)

	cli := e.cliSession(t, e.f.MemberID)
	sub := TokenSubject{UserID: e.f.MemberID, CLISessionID: cli, Expiry: time.Now().Add(time.Second)}
	short, err := e.svc.RedeemAppToken(t.Context(), e.f.OrgID, e.f.GatewayID, e.site, tokenHash("short"), sub)
	require.NoError(t, err)
	_, err = e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, tokenHash("short"))
	require.NoError(t, err, "a live token session")
	revoked := TokenSubject{UserID: e.f.MemberID, CLISessionID: e.cliSession(t, e.f.MemberID), Expiry: time.Now().Add(time.Hour)}
	_, err = e.svc.RedeemAppToken(t.Context(), e.f.OrgID, e.f.GatewayID, e.site, tokenHash("revoked-cli"), revoked)
	require.NoError(t, err)
	e.exec(t, "UPDATE cli_session SET revoked_at = now() WHERE id = $1", revoked.CLISessionID)
	_, err = e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, tokenHash("revoked-cli"))
	require.ErrorIs(t, err, apperr.ErrNotFound, "a revoked CLI session")

	e.svc.apps.idle = time.Second
	e.exec(t, "UPDATE app_session SET last_seen_at = now() WHERE id = $1", s.ID) // the statements above may take over a second under load
	_, err = e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, h)
	require.NoError(t, err, "a session seen within the idle timeout")
	time.Sleep(1100 * time.Millisecond)
	_, err = e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, h)
	require.ErrorIs(t, err, apperr.ErrNotFound, "an idle session")
	e.svc.apps.idle = 0
	_, err = e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, tokenHash("short"))
	require.ErrorIs(t, err, apperr.ErrNotFound, "an expired session (expired at %s)", short.ExpiresAt)
}

// appSessionOf starts an http session linked to the app session.
func (e appEnv) appSessionOf(t *testing.T, s AppSession) uuid.UUID {
	t.Helper()
	id, err := e.svc.Start(t.Context(), e.httpStart(s))
	require.NoError(t, err)
	return id
}

func TestEndRevokesAppSession(t *testing.T) {
	for _, reason := range []string{"logout", "terminated"} {
		t.Run(reason, func(t *testing.T) {
			e := newAppEnv(t)
			s, h := e.login(t)
			_, err := e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, h)
			require.NoError(t, err, "a live app session before End")
			require.NoError(t, e.svc.End(t.Context(), e.f.OrgID, e.f.InstanceID, e.appSessionOf(t, s), reason, nil, nil))
			_, err = e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, h)
			require.ErrorIs(t, err, apperr.ErrNotFound)
			var data string
			require.NoError(t, e.pool.QueryRow(t.Context(),
				"SELECT data::text FROM audit_event WHERE action = 'app.session.end'").Scan(&data))
			assert.JSONEq(t, `{"app_session_id": "`+s.ID.String()+`", "reason": "`+reason+`"}`, data)
		})
	}
	t.Run("idle_timeout", func(t *testing.T) {
		e := newAppEnv(t)
		s, h := e.login(t)
		require.NoError(t, e.svc.End(t.Context(), e.f.OrgID, e.f.InstanceID, e.appSessionOf(t, s), "idle_timeout", nil, nil))
		_, err := e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, h)
		require.NoError(t, err, "another reason keeps the app session")
		assert.NotContains(t, dbtest.AuditActions(t, e.pool), "app.session.end")
	})
}

// TestBrowserAppSessionBoundByUserSession: an app session from a login code
// ends no later than its browser session; a code of an expired browser
// session is refused and stays unspent.
func TestBrowserAppSessionBoundByUserSession(t *testing.T) {
	e := newAppEnv(t)
	e.exec(t, "UPDATE user_session SET expires_at = now() + interval '30 minutes' WHERE id = $1", e.userSession)
	s, h := e.login(t)
	assert.WithinDuration(t, time.Now().Add(30*time.Minute), s.ExpiresAt, time.Minute, "the app session outlives its browser session")
	_, err := e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, h)
	require.NoError(t, err, "a live browser session")

	code := e.openCode(t)
	e.exec(t, "UPDATE user_session SET expires_at = now() - interval '1 second' WHERE id = $1", e.userSession)
	_, err = e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, h)
	require.ErrorIs(t, err, apperr.ErrNotFound, "an expired browser session")
	_, _, err = e.redeem(t, code)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.True(t, e.unspent(t, code))
}
