package relay

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
)

// rateKey is the key that counts the tokens of p's user at sshIP.
func rateKey(p principal.Principal) string { return "relay:" + sshIP + ":" + p.UserID.String() }

// A token counts for its user at the address, the run token of an agent for
// its sponsor; every other request counts for the address alone. The count
// comes first: over the limit nobody learns more, not even that a login is
// missing.
func TestRelayCountsBeforeAuth(t *testing.T) {
	cookie, unknown, run := cli, cli, cli
	cookie.AuthMethod, unknown.AuthMethod = principal.AuthMethodCookie, ""
	run.AgentID, run.RunID = new(uuid.New()), new(uuid.New())
	type count struct {
		key   string
		limit int
	}
	user, address := count{rateKey(cli), 120}, count{"relay:" + sshIP, 30}
	for name, tc := range map[string]struct {
		p      *principal.Principal
		want   count
		status int // within the limit; the pool id is malformed
	}{
		"cli token":      {&cli, user, http.StatusNotFound},
		"run token":      {&run, user, http.StatusNotFound},
		"no principal":   {nil, address, http.StatusUnauthorized},
		"cookie session": {&cookie, address, http.StatusUnauthorized},
		"no method":      {&unknown, address, http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			r, spy := idleSSH(t, nil)
			var got []count
			within := true
			r.allow = func(_ context.Context, key string, limit int) (bool, error) {
				got = append(got, count{key, limit})
				return within, nil
			}
			srv := serveSSH(t, r, tc.p)
			assert.Equal(t, tc.status, refusedSSH(t, srv, "not-a-uuid").status)
			assert.Equal(t, []count{tc.want}, got)
			within = false
			assert.Equal(t, http.StatusTooManyRequests, refusedSSH(t, srv, uuid.NewString()).status)
			assert.Empty(t, spy.list(), "no pool lookup, no ticket")
		})
	}
}

// opened sets the opens under key to n, in this window and the next: the test
// may cross into it. Tests call it again before the open over the limit, as the
// last allowed one may have counted in the window before.
func opened(t *testing.T, c *cluster, key string, n int) {
	t.Helper()
	_, err := c.sys.Exec(t.Context(), `INSERT INTO rate_limit (key, window_start, count)
		SELECT $1, date_trunc('minute', now()) + n * interval '1 minute', $2 FROM generate_series(0, 1) n
		ON CONFLICT (key, window_start) DO UPDATE SET count = excluded.count`, key, n)
	require.NoError(t, err)
}

// The 121st open of a user at an address within a minute is refused before the
// pool is looked up. Another user of the address, the user at another address
// and requests without a token go on.
func TestRelayRateLimitPerUser(t *testing.T) {
	c, spy, g := wsRelay(t, nil)
	b := c.rs[0]
	srv := serveSSH(t, b, &cli)
	opened(t, c, rateKey(cli), 119)

	mustSSH(t, srv, uuid.New())
	take(t, g.ids)
	n := len(spy.list())
	opened(t, c, rateKey(cli), 120)
	got := refusedSSH(t, srv, uuid.NewString())
	assert.Equal(t, http.StatusTooManyRequests, got.status)
	assert.Equal(t, "too many connections, try again later\n", got.body)
	assert.Equal(t, "60", got.header.Get("Retry-After"))
	assert.Len(t, spy.list(), n, "no pool lookup, no ticket")
	assert.EqualValues(t, 1, rejected(t, b, "rate"))

	other := cli
	other.UserID = uuid.New()
	mustSSH(t, serveSSH(t, b, &other), uuid.New())
	elsewhere, _, err := dialSSH(t, srv, uuid.NewString(), "203.0.113.8") //nolint:bodyclose // websocket.Dial owns the body
	require.NoError(t, err, "another address")
	_ = elsewhere.CloseNow()
	assert.Equal(t, http.StatusUnauthorized, refusedSSH(t, serveSSH(t, b, nil), uuid.NewString()).status)
}

// The 31st request without a token from an address within a minute is refused
// as such; the users of the address go on.
func TestRelayRateLimitWithoutToken(t *testing.T) {
	c, _, _ := wsRelay(t, nil)
	b := c.rs[0]
	srv := serveSSH(t, b, nil)
	opened(t, c, "relay:"+sshIP, 29)

	assert.Equal(t, http.StatusUnauthorized, refusedSSH(t, srv, uuid.NewString()).status)
	opened(t, c, "relay:"+sshIP, 30)
	got := refusedSSH(t, srv, uuid.NewString())
	assert.Equal(t, http.StatusTooManyRequests, got.status)
	assert.Equal(t, "60", got.header.Get("Retry-After"))
	assert.EqualValues(t, 1, rejected(t, b, "rate"))

	mustSSH(t, serveSSH(t, b, &cli), uuid.New())
}
