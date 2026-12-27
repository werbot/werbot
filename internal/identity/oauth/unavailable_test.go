package oauth_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// outageStand is a stand and a second replica of its server, the one that loses the database;
// b is an organization that nothing here concerns.
type outageStand struct {
	stand
	replica stand
	o       *dbtest.Outage
	b       dbtest.Tenant
}

func newOutageStand(t *testing.T, agents oauth.Agents) outageStand {
	t.Helper()
	s := outageStand{stand: newAgentStand(t, agents)}
	s.b = dbtest.NewTenant(t, s.pool, "b")
	pool, o := dbtest.WithOutage(t, s.app)
	s.o, s.replica = o, s.stand
	s.replica.p, s.replica.srv = serveProvider(t, pool, s.keys, agents, s.srv.URL)
	return s
}

// ended is why the CLI session of the member has ended, "" while it is live.
func (s outageStand) ended(t *testing.T) (reason string) {
	t.Helper()
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT coalesce(revoke_reason, '') FROM cli_session WHERE user_id = $1", s.fx.MemberID).Scan(&reason))
	return reason
}

// ask sends form to /oauth/token of s: the answer and its Retry-After.
func ask(t *testing.T, s stand, form url.Values) (tr tokenResponse, retry string) {
	t.Helper()
	form.Set("client_id", oauth.ClientCLI)
	res, err := http.PostForm(s.srv.URL+"/oauth/token", form)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	assert.Equal(t, "application/json", res.Header.Get("Content-Type"))
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(body, &tr), "one JSON document: %s", body)
	tr.Status = res.StatusCode
	return tr, res.Header.Get("Retry-After")
}

// requireAskAgain checks that nobody got a token and that the client hears to try again: a
// device in the only words that do not end its polling (RFC 8628 §3.5).
func requireAskAgain(t *testing.T, form url.Values, got tokenResponse, retry string) {
	t.Helper()
	want, after := tokenResponse{Status: http.StatusServiceUnavailable, Error: "temporarily_unavailable"}, "5"
	if form.Has("device_code") {
		want, after = tokenResponse{Status: http.StatusBadRequest, Error: "slow_down"}, ""
	}
	require.Equal(t, want, got)
	require.Equal(t, after, retry)
}

// tokenGrants are the requests for a token with the statements that find and spend the grant
// and the table that it is in.
var tokenGrants = map[string]struct {
	prepare            func(*testing.T, stand) url.Values
	find, spend, table string
}{
	"refresh token": {func(t *testing.T, s stand) url.Values {
		return url.Values{"grant_type": {"refresh_token"}, "refresh_token": {newSession(t, s).RefreshToken}}
	}, "GetLiveCLISession", "RotateCLISession", "cli_session"},
	"code": {func(t *testing.T, s stand) url.Values {
		code, verifier := login(t, s, s.fx.MemberID)
		return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier}, "redirect_uri": {testRedirect}}
	}, "GetAuthRequestByCode", "ConsumeAuthRequest", "oauth_auth_request"},
	"device code": {func(t *testing.T, s stand) url.Values {
		dr := startDevice(t, s.srv)
		require.NoError(t, s.p.ApproveDeviceCode(t.Context(), cookieAs(s.fx, s.fx.MemberID), dr.UserCode))
		return url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "device_code": {dr.DeviceCode}}
	}, "PollDeviceCode", "ConsumeDeviceCode", "oauth_device_code"},
	"token exchange": {func(t *testing.T, s stand) url.Values {
		return exchangeForm(sponsorToken(t, s, s.fx.MemberID))
	}, "LiveCLISessionMember", "", "cli_session"},
}

// TestTokenWithoutDatabase: while the database is busy or away nobody gets a token, no
// request is told that its grant is bad, and the same request gets its tokens later.
func TestTokenWithoutDatabase(t *testing.T) {
	for name, g := range tokenGrants {
		for fault, begin := range map[string]func(*testing.T, outageStand){
			"held": func(t *testing.T, s outageStand) {
				free := held(t, s.pool, "LOCK TABLE "+g.table+" IN ACCESS EXCLUSIVE MODE")
				time.AfterFunc(2*time.Second, free)
			},
			"lost at the lookup":     func(_ *testing.T, s outageStand) { s.o.Lose(g.find, false) },
			"away from the lookup":   func(_ *testing.T, s outageStand) { s.o.Lose(g.find, true) },
			"away from the spending": func(_ *testing.T, s outageStand) { s.o.Lose(g.spend, true) },
			"away from the start":    func(_ *testing.T, s outageStand) { s.o.Lose("BEGIN", true) },
		} {
			if fault == "away from the spending" && g.spend == "" {
				continue
			}
			t.Run(name+" "+fault, func(t *testing.T) {
				t.Parallel()
				s := newOutageStand(t, newAgents(time.Hour))
				rows := dbtest.Rows(t, s.pool, s.b.ID)
				form := g.prepare(t, s.stand)
				begin(t, s)
				got, retry := ask(t, s.replica, form)
				requireAskAgain(t, form, got, retry)
				s.o.Back()
				require.Eventually(t, func() bool {
					got, _ = ask(t, s.replica, form)
					return got.Status == http.StatusOK
				}, 10*time.Second, 200*time.Millisecond, "the same request later")
				assert.NotEmpty(t, got.AccessToken)
				assert.Equal(t, rows, dbtest.Rows(t, s.pool, s.b.ID))
			})
		}
	}
}

// TestExchangeRunWithoutDatabase: the same when the run of the agent cannot be started now.
func TestExchangeRunWithoutDatabase(t *testing.T) {
	agents := newAgents(time.Hour)
	s := newAgentStand(t, agents)
	form := exchangeForm(sponsorToken(t, s, s.fx.MemberID))
	agents.err = apperr.ErrUnavailable
	got, retry := ask(t, s, form)
	requireAskAgain(t, form, got, retry)
	agents.err = nil
	got, _ = ask(t, s, form)
	assert.Equal(t, http.StatusOK, got.Status, got.Error)
}

// TestRotationAnswerLost: the answer to the COMMIT that stored the new refresh token is lost,
// with the connection or without a sign of it, or the answer to the statement before it. The
// same request finds out what became of it and gives the token in force to the client, once;
// an old token that comes in another request still ends the session.
func TestRotationAnswerLost(t *testing.T) {
	for name, lose := range map[string]func(*dbtest.Outage){
		"connection": func(o *dbtest.Outage) { o.LoseCommit("RotateCLISession", false) },
		"silence":    func(o *dbtest.Outage) { o.MuteCommit("RotateCLISession") },
		"statement":  func(o *dbtest.Outage) { o.Mute("RotateCLISession") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testAnswerLost(t, lose)
		})
	}
}

func testAnswerLost(t *testing.T, lose func(*dbtest.Outage)) {
	s := newOutageStand(t, nil)
	rows := dbtest.Rows(t, s.pool, s.b.ID)
	old := newSession(t, s.stand).RefreshToken
	lose(s.o)
	got := refresh(t, s.replica, old)
	require.Equal(t, http.StatusOK, got.Status, got.Error)
	require.Empty(t, s.ended(t), "the repeat is no second use")
	next := refresh(t, s.stand, got.RefreshToken)
	require.Equal(t, http.StatusOK, next.Status, "the token that the client got is the one in force")

	requireInvalidGrant(t, refresh(t, s.replica, got.RefreshToken))
	assert.Equal(t, "refresh_reuse", s.ended(t))
	requireInvalidGrant(t, refresh(t, s.stand, next.RefreshToken))
	assert.Equal(t, rows, dbtest.Rows(t, s.pool, s.b.ID))
}

// TestRotationEndedMeanwhile: a session that ends while the COMMIT of its rotation has no
// answer gives no token: the repeat asks for a live one.
func TestRotationEndedMeanwhile(t *testing.T) {
	for name, end := range map[string]func(*testing.T, outageStand, string){
		"revoked": func(t *testing.T, s outageStand, _ string) {
			exec(t, s.stand, "UPDATE cli_session SET revoked_at = now(), revoke_reason = 'admin' WHERE user_id = $1", s.fx.MemberID)
		},
		"member disabled": func(t *testing.T, s outageStand, _ string) {
			exec(t, s.stand, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", s.fx.MemberID)
		},
		"old token used by another": func(t *testing.T, s outageStand, old string) {
			requireInvalidGrant(t, refresh(t, s.stand, old))
			assert.Equal(t, "refresh_reuse", s.ended(t))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newOutageStand(t, nil)
			old := newSession(t, s.stand).RefreshToken
			s.o.MuteCommit("RotateCLISession")
			answer := make(chan tokenResponse, 1)
			go func() { answer <- refresh(t, s.replica, old) }()
			for stored := false; !stored; time.Sleep(20 * time.Millisecond) {
				require.Empty(t, answer, "no answer yet")
				require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT prev_refresh_hash IS NOT NULL FROM cli_session WHERE user_id = $1", s.fx.MemberID).Scan(&stored))
			}
			end(t, s, old)
			requireInvalidGrant(t, <-answer)
		})
	}
}

// TestTokenReadOnly: a database that takes no changes, such as a primary that has stepped
// down, is away for a token request.
func TestTokenReadOnly(t *testing.T) {
	for name, g := range tokenGrants {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			agents := newAgents(time.Hour)
			s := newAgentStand(t, agents)
			form := g.prepare(t, s)
			cfg := s.app.Config()
			cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
			pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
			require.NoError(t, err)
			t.Cleanup(pool.Close)
			old := s
			old.p, old.srv = serveProvider(t, pool, s.keys, agents, s.srv.URL)
			got, retry := ask(t, old, form)
			requireAskAgain(t, form, got, retry)
			got, _ = ask(t, s, form)
			assert.Equal(t, http.StatusOK, got.Status, got.Error)
		})
	}
}

// TestRotationUnanswered: the database stays away after it has stored the new token, so the
// client cannot get it. The answer comes within the time that the CLI waits, and a repeat is
// a second use of the old token: the session ends.
func TestRotationUnanswered(t *testing.T) {
	s := newOutageStand(t, nil)
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {newSession(t, s.stand).RefreshToken}}
	s.o.LoseCommit("RotateCLISession", true)
	begin := time.Now()
	got, retry := ask(t, s.replica, form)
	requireAskAgain(t, form, got, retry)
	assert.Less(t, time.Since(begin), 15*time.Second)
	s.o.Back()
	requireInvalidGrant(t, refresh(t, s.stand, form.Get("refresh_token")))
	assert.Equal(t, "refresh_reuse", s.ended(t))
}

// TestTokenSilence: a database that says nothing at all does not keep the client of a token
// request longer than the 30 s that the CLI waits.
func TestTokenSilence(t *testing.T) {
	t.Parallel()
	s := newOutageStand(t, nil)
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {newSession(t, s.stand).RefreshToken}}
	s.o.Mute("GetLiveCLISession")
	begin := time.Now()
	got, retry := ask(t, s.replica, form)
	requireAskAgain(t, form, got, retry)
	assert.Less(t, time.Since(begin), 25*time.Second)
	assert.Empty(t, s.ended(t))
}

// TestRotationHeld: others hold the session longer than all tries of a rotation.
func TestRotationHeld(t *testing.T) {
	t.Parallel()
	s := newStand(t)
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {newSession(t, s).RefreshToken}}
	free := held(t, s.pool, "SELECT FROM cli_session FOR UPDATE")
	begin := time.Now()
	got, retry := ask(t, s, form)
	requireAskAgain(t, form, got, retry)
	assert.Less(t, time.Since(begin), 15*time.Second)
	free()
	got, _ = ask(t, s, form)
	assert.Equal(t, http.StatusOK, got.Status, got.Error)
}
