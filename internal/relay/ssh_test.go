package relay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

func TestRelaySSHHandlerBridges(t *testing.T) {
	c, spy, g := wsRelay(t, nil)
	b, pool := c.rs[0], uuid.New()
	ws := mustSSH(t, serveSSH(t, b, &cli), pool)
	gw := peer(t, g)
	assert.Equal(t, []string{"check " + pool.String(), "relay " + pool.String() + " " + b.cfg.InstanceID.String() + " " + sshIP},
		spy.list(), "the pool is checked first; the ticket is for this replica and the client's address")
	assert.EqualValues(t, 1, streamsOf(t, b, "ssh"))
	assert.Zero(t, streamsOf(t, b, "web"))

	send(t, ws, websocket.MessageBinary, "SSH-2.0-test\r\n")
	assert.Equal(t, "SSH-2.0-test\r\n", readData(t, gw))
	require.NoError(t, gw.Resize(80, 24), "a window has no meaning here and is dropped")
	require.NoError(t, gw.Write([]byte("SSH-2.0-werbot\r\n")))
	typ, msg := recv(t, ws)
	assert.Equal(t, websocket.MessageBinary, typ)
	assert.Equal(t, "SSH-2.0-werbot\r\n", msg)

	require.NoError(t, gw.Close(ReasonClosed))
	code, reason := closed(t, ws)
	assert.Equal(t, [2]any{websocket.StatusNormalClosure, ReasonClosed}, [2]any{code, reason})
	drained(t, b)
}

// Only a Bearer token opens a relay: anything else is refused before the
// upgrade and learns nothing about the pool.
func TestRelayUnauthenticated(t *testing.T) {
	r, spy := idleSSH(t, apperr.ErrPermissionDenied)
	pool := uuid.New()
	closed(t, mustSSH(t, serveSSH(t, r, &cli), pool)) // its ticket is asked for by then
	n := len(spy.list())
	require.Equal(t, "check "+pool.String(), spy.list()[0], "a Bearer token reaches the pool")

	cookie := cli
	cookie.AuthMethod = principal.AuthMethodCookie
	unknown := cli
	unknown.AuthMethod = ""
	for name, p := range map[string]*principal.Principal{"no principal": nil, "cookie session": &cookie, "no method": &unknown} {
		got := refusedSSH(t, serveSSH(t, r, p), pool.String())
		assert.Equal(t, http.StatusUnauthorized, got.status, name)
	}
	assert.Len(t, spy.list(), n, "no pool is looked up")
	assert.EqualValues(t, 3, rejected(t, r, "auth"))
}

// Every open counts for its address, also one without a token: over the limit
// it learns only that.
func TestRelayCountsBeforeAuth(t *testing.T) {
	r, spy := idleSSH(t, nil)
	keys, within := []string{}, true
	r.allow = func(_ context.Context, key string) (bool, error) { keys = append(keys, key); return within, nil }
	srv := serveSSH(t, r, nil)
	assert.Equal(t, http.StatusUnauthorized, refusedSSH(t, srv, uuid.NewString()).status)
	assert.Equal(t, []string{"relay:" + sshIP}, keys)
	within = false
	assert.Equal(t, http.StatusTooManyRequests, refusedSSH(t, srv, uuid.NewString()).status)
	assert.Empty(t, spy.list())
}

// A pool the caller cannot reach answers like one that cannot exist, issues
// no ticket and tells no gateway.
func TestRelayRejectsForeignPool(t *testing.T) {
	c, spy, g := wsRelay(t, nil)
	b, own := c.rs[0], uuid.New()
	c.tk.pool = own
	srv := serveSSH(t, b, &cli)
	mustSSH(t, srv, own)
	take(t, g.ids)
	before := spy.list()

	foreign := uuid.New()
	want := refusedSSH(t, srv, foreign.String())
	assert.Equal(t, http.StatusNotFound, want.status)
	assert.Equal(t, "not found\n", want.body)
	for _, id := range []string{"not-a-uuid", "00000000-0000-0000-0000-00000000000g", "%2e%2e"} {
		assert.Equal(t, want, refusedSSH(t, srv, id), id)
	}
	assert.Equal(t, append(before, "check "+foreign.String()), spy.list(), "no ticket")
	assert.EqualValues(t, 4, rejected(t, b, "not_found"))

	mustSSH(t, srv, own)
	take(t, g.ids)
	assert.Empty(t, g.ids, "the gateway heard of the two opened relays only")
}

func TestRelayCheckFails(t *testing.T) {
	r, spy := idleSSH(t, nil)
	r.tickets.(*spyTickets).checkErr = errors.New("db down")
	pool := uuid.New()
	got := refusedSSH(t, serveSSH(t, r, &cli), pool.String())
	assert.Equal(t, http.StatusServiceUnavailable, got.status)
	assert.NotContains(t, got.body, "db down")
	assert.Equal(t, []string{"check " + pool.String()}, spy.list(), "no ticket")

	r.allow = func(context.Context, string) (bool, error) { return false, errors.New("db down") }
	got = refusedSSH(t, serveSSH(t, r, &cli), pool.String())
	assert.Equal(t, http.StatusServiceUnavailable, got.status, "an uncounted open is refused")
	assert.Len(t, spy.list(), 1)
}

// The 31st open of an address within a minute is refused before the pool is
// looked up; another address goes on.
func TestRelayRateLimitPerIP(t *testing.T) {
	c, spy, g := wsRelay(t, nil)
	b := c.rs[0]
	srv := serveSSH(t, b, &cli)
	// 29 opens are counted already, in this window and the next: the test may cross into it
	_, err := c.sys.Exec(t.Context(), `INSERT INTO rate_limit (key, window_start, count)
		SELECT 'relay:' || $1, date_trunc('minute', now()) + n * interval '1 minute', 29 FROM generate_series(0, 1) n`, sshIP)
	require.NoError(t, err)

	mustSSH(t, srv, uuid.New())
	take(t, g.ids)
	n := len(spy.list())
	got := refusedSSH(t, srv, uuid.NewString())
	assert.Equal(t, http.StatusTooManyRequests, got.status)
	assert.Equal(t, "60", got.header.Get("Retry-After"))
	assert.Len(t, spy.list(), n, "no pool lookup, no ticket")
	assert.EqualValues(t, 1, rejected(t, b, "rate"))

	c2, _, err := dialSSH(t, srv, uuid.NewString(), "203.0.113.8") //nolint:bodyclose // websocket.Dial owns the body
	require.NoError(t, err, "another address")
	_ = c2.CloseNow()
}

// Without a client address the network rules have nothing to decide on: the
// request is refused before it uses anything.
func TestRelayNeedsClientIP(t *testing.T) {
	c, spy, g := wsRelay(t, nil)
	b, pool := c.rs[0], uuid.New()
	opens := func() (n int) {
		require.NoError(t, c.sys.QueryRow(t.Context(), "SELECT coalesce(sum(count), 0) FROM rate_limit WHERE key LIKE 'relay:%'").Scan(&n))
		return n
	}
	mustSSH(t, serveSSH(t, b, &cli), pool)
	take(t, g.ids)
	require.Equal(t, 1, opens(), "with an address the open is counted")
	before := spy.list()

	bare := http.NewServeMux() // without the client IP middleware
	bare.HandleFunc("GET /v1/ssh/{pool_id}", func(w http.ResponseWriter, req *http.Request) {
		b.SSHHandler().ServeHTTP(w, req.WithContext(principal.With(req.Context(), cli)))
	})
	srv := httptest.NewServer(bare)
	t.Cleanup(srv.Close)
	assert.Equal(t, http.StatusServiceUnavailable, refusedSSH(t, srv, pool.String()).status)
	assert.Equal(t, 1, opens(), "the rate limit is not used")
	assert.Equal(t, before, spy.list(), "no pool lookup, no ticket")
}

func TestRelayAdmitHook(t *testing.T) {
	r, spy := idleSSH(t, apperr.ErrPermissionDenied)
	pool := uuid.New()
	srv := serveSSH(t, r, &cli)
	closed(t, mustSSH(t, srv, pool)) // no hook, no limit

	var org uuid.UUID
	r.cfg.Admit = func(_ context.Context, id uuid.UUID) error { org = id; return nil }
	closed(t, mustSSH(t, srv, pool))
	assert.Equal(t, cli.OrgID, org)
	n := len(spy.list())

	org = uuid.Nil
	assert.Equal(t, http.StatusNotFound, refusedSSH(t, srv, "not-a-uuid").status)
	assert.Equal(t, uuid.Nil, org, "a malformed id does not reach the plan check")

	r.cfg.Admit = func(context.Context, uuid.UUID) error { return errors.New("plan allows 5 relay connections") }
	got := refusedSSH(t, srv, pool.String())
	assert.Equal(t, http.StatusTooManyRequests, got.status)
	assert.Equal(t, "plan allows 5 relay connections\n", got.body)
	assert.Len(t, spy.list(), n, "no pool lookup, no ticket")
	assert.EqualValues(t, 1, rejected(t, r, "plan_limit"))
}

func TestRelayOpenAcrossReplicas(t *testing.T) {
	c := newCluster(t, 3, nil)
	b, bridge := c.rs[1], c.rs[2]
	g := startGateway(t, c, bridge)
	ws := mustSSH(t, serveSSH(t, b, &cli), uuid.New())
	gw := peer(t, g)

	up := strings.Repeat("0123456789abcdef", 1<<16) // 1 MiB
	go func() {
		for rest := up; rest != ""; rest = rest[64<<10:] {
			if ws.Write(context.Background(), websocket.MessageBinary, []byte(rest[:64<<10])) != nil {
				return
			}
		}
	}()
	var got strings.Builder
	for got.Len() < len(up) {
		got.WriteString(readData(t, gw))
	}
	assert.True(t, up == got.String(), "1 MiB reaches the gateway whole and in order")

	down := strings.Repeat("fedcba9876543210", 1<<16)
	require.NoError(t, gw.Write([]byte(down)))
	got.Reset()
	for got.Len() < len(down) {
		_, m := recv(t, ws)
		got.WriteString(m)
	}
	assert.True(t, down == got.String(), "1 MiB reaches the client whole and in order")

	for _, r := range []*Relay{b, bridge} {
		assert.EqualValues(t, 1, streamsOf(t, r, "ssh"))
		assert.Zero(t, streamsOf(t, r, "web"))
	}
	require.NoError(t, ws.Close(websocket.StatusNormalClosure, ""))
	assert.Equal(t, ReasonClosed, readClose(t, gw))
	drained(t, b, bridge)
}

// A message over 64 KiB ends its relay; text messages carry nothing and are
// dropped.
func TestRelayReadLimit(t *testing.T) {
	c, _, g := wsRelay(t, nil)
	b := c.rs[0]
	ws := mustSSH(t, serveSSH(t, b, &cli), uuid.New())
	gw := peer(t, g)
	send(t, ws, websocket.MessageText, `{"type":"resize","cols":100,"rows":30}`)
	send(t, ws, websocket.MessageText, `{"type":"terminate"}`)
	send(t, ws, websocket.MessageBinary, strings.Repeat("a", 64<<10))
	assert.Len(t, readData(t, gw), 64<<10, "the first thing the gateway gets")

	send(t, ws, websocket.MessageBinary, strings.Repeat("a", 64<<10+1))
	code, _ := closed(t, ws)
	assert.Equal(t, websocket.StatusMessageTooBig, code)
	assert.Equal(t, ReasonClosed, readClose(t, gw))
	drained(t, b)
}

func TestRelayMetricKinds(t *testing.T) {
	r := New(nil, newCA(t), nil, Config{InstanceID: uuid.New()}, nil)
	assert.Zero(t, streamsOf(t, r, "web"))
	assert.Zero(t, streamsOf(t, r, "ssh"))
}

// A plain request is refused after the checks, like any request the upgrade
// does not fit.
func TestRelayPlainRequest(t *testing.T) {
	r, spy := idleSSH(t, nil)
	srv := serveSSH(t, r, &cli)
	res, err := srv.Client().Get(srv.URL + "/v1/ssh/" + uuid.NewString())
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, res.Body)
	assert.Equal(t, http.StatusUpgradeRequired, res.StatusCode)
	assert.Len(t, spy.list(), 1, "checked, but no ticket")
}
