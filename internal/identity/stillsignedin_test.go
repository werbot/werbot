package identity

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestStillSignedIn: while a request is served, its sign-in counts as ended once it, its
// person or one of their rights is gone, for a browser session and for a token of the CLI.
// A second factor that was just verified, or a change of somebody else, does not end it.
func TestStillSignedIn(t *testing.T) {
	s := newCLIStand(t)
	system := dbtest.SystemPool(t, s.pool)
	org, orgB := seedOrg(t, s.pool, "Acme"), seedOrg(t, s.pool, "Other")
	bob := seedUser(t, s.pool, orgB, "bob", principal.RoleAdmin)
	again := StillSignedIn(s.svc, s.prov)
	for name, c := range map[string]struct {
		change string // SQL with the user as $1
		ended  bool
		only   string // the kind of a sign-in it is for
	}{
		"nothing":            {"SELECT $1::uuid", false, ""},
		"signed out":         {"DELETE FROM user_session WHERE user_id = $1", true, "browser"},
		"revoked":            {"UPDATE cli_session SET revoked_at = now() WHERE user_id = $1", true, "cli"},
		"disabled":           {"UPDATE membership SET disabled_at = now(), disabled_reason = 'admin' WHERE user_id = $1", true, ""},
		"demoted":            {"UPDATE membership SET role = 'member' WHERE user_id = $1", true, ""},
		"no instance admin":  {"UPDATE users SET instance_admin = false WHERE id = $1", true, ""},
		"suspended":          {"UPDATE organization SET state = 'suspended' WHERE id = (SELECT org_id FROM membership WHERE user_id = $1)", true, ""},
		"a factor is needed": {"UPDATE org_setting SET require_mfa = 'admins' WHERE org_id = (SELECT org_id FROM membership WHERE user_id = $1)", true, ""},
		"factor taken back":  {"UPDATE user_session SET mfa_at = NULL WHERE user_id = $1", true, "browser"},
		"factor again":       {"UPDATE user_session SET mfa_at = now() WHERE user_id = $1", false, "browser"},
		"seen again":         {"UPDATE user_session SET last_seen_at = now() - interval '1 hour' WHERE user_id = $1", false, "browser"},
	} {
		for _, kind := range []string{"browser", "cli"} {
			if c.only != "" && c.only != kind {
				continue
			}
			login := "u" + uuid.NewString()[:8]
			alice := seedUser(t, s.pool, org, login, principal.RoleAdmin)
			_, err := system.Exec(t.Context(), "UPDATE users SET instance_admin = true WHERE id = $1", alice)
			require.NoError(t, err)
			req := func(user uuid.UUID, login string, org uuid.UUID) *http.Request {
				r := httptest.NewRequest(http.MethodPost, "/", nil)
				if kind == "cli" {
					r.Header.Set("Authorization", "Bearer "+s.cliLogin(t, org, user).AccessToken)
				} else {
					_, token := loginCtx(t, s.svc, login)
					r.AddCookie(newSessionCookie(token, sessionMaxAge, true))
				}
				return r
			}
			r, other := req(alice, login, org), req(bob, "bob", orgB)
			_, err = system.Exec(t.Context(), "UPDATE user_session SET mfa_at = now() - interval '1 minute' WHERE user_id = $1", alice)
			require.NoError(t, err)
			for _, p := range []**http.Request{&r, &other} {
				Middleware(s.svc, s.prov)(http.HandlerFunc(func(_ http.ResponseWriter, in *http.Request) { *p = in })).ServeHTTP(httptest.NewRecorder(), *p)
				require.NoError(t, again(*p), "control: %s, %s", name, kind)
			}

			_, err = system.Exec(t.Context(), c.change, alice)
			require.NoError(t, err)
			if c.ended {
				assert.ErrorIs(t, again(r), apperr.ErrUnauthenticated, "%s, %s", name, kind)
			} else {
				assert.NoError(t, again(r), "%s, %s", name, kind)
			}
			assert.NoError(t, again(other), "organization B: %s, %s", name, kind)
			_, err = system.Exec(t.Context(), "UPDATE organization SET state = 'active' WHERE id = $1", org)
			require.NoError(t, err)
			_, err = system.Exec(t.Context(), "UPDATE org_setting SET require_mfa = 'off' WHERE org_id = $1", org)
			require.NoError(t, err)
		}
	}
}

// TestStillSignedInUnread: a sign-in that cannot be read is not said to have ended.
func TestStillSignedInUnread(t *testing.T) {
	svc, pool, _ := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleAdmin)
	ctx, token := loginCtx(t, svc, "alice")
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
	r.AddCookie(newSessionCookie(token, sessionMaxAge, true))
	require.NoError(t, StillSignedIn(svc, nil)(r), "control")
	svc.pool.Close()
	err := StillSignedIn(svc, nil)(r)
	require.Error(t, err)
	assert.NotErrorIs(t, err, apperr.ErrUnauthenticated)
}
