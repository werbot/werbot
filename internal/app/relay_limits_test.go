package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// statementCount counts the statements a pool sends, BEGIN and COMMIT too, and
// runs before, when set, ahead of the third one.
type statementCount struct {
	atomic.Int64
	before func()
}

func (c *statementCount) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	if c.Add(1) == 3 && c.before != nil {
		c.before()
	}
	return ctx
}

func (*statementCount) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// pooledPlans is a planSource that needs a connection of pool to answer.
type pooledPlans struct {
	*planSource
	pool *pgxpool.Pool
}

func (p pooledPlans) Plan(ctx context.Context, orgID uuid.UUID) (sdk.Plan, error) {
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return sdk.Plan{}, err
	}
	conn.Release()
	return p.planSource.Plan(ctx, orgID)
}

// TestRelayLimitOfPlan: the relay of A gets the smaller of its plan and
// org_limit, and a refusal once that many sessions are open through any
// replica; B, whose plan sets no limit, gets none. Without a source of plans
// and a row of org_limit the check is one read. The plan is asked for before
// the check takes a connection: here the pool has one.
func TestRelayLimitOfPlan(t *testing.T) {
	base, _ := dbtest.New(t)
	sys, statements := dbtest.SystemPool(t, base), &statementCount{}
	cfg := base.Config()
	cfg.MaxConns, cfg.ConnConfig.Tracer = 1, statements
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	a, b, src := dbtest.Org(t, base), dbtest.Org(t, base), newPlanSource()
	src.set(a, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitRelayConnections: 3}})
	plans := limits.NewPlans(slog.New(slog.DiscardHandler))
	admit := relayLimit(pool, limits.New(plans))
	want := func(org uuid.UUID, limit, sent int64) {
		t.Helper()
		statements.Store(0)
		got, err := admit(t.Context(), org)
		require.NoError(t, err)
		assert.Equal(t, limit, got)
		assert.Equal(t, sent, statements.Load(), "statements")
	}
	refused := func(ctx context.Context, org uuid.UUID) error {
		t.Helper()
		_, err := admit(ctx, org)
		require.Error(t, err)
		return err
	}
	open := func(org uuid.UUID) {
		t.Helper()
		_, err := sys.Exec(t.Context(), "INSERT INTO session (org_id, client_ip, kind, transport) VALUES ($1, '10.0.0.1', 'terminal', 'relay')", org)
		require.NoError(t, err)
	}

	_, err = admit(t.Context(), a) // the pool connects
	require.NoError(t, err)
	want(a, 0, 3) // no source of plans: BEGIN, org_limit, COMMIT
	require.NoError(t, plans.SetSource(pooledPlans{src, pool}))
	want(b, 0, 3)
	want(a, 3, 6) // and org_limit, the lock and the count of the check
	setOrgLimits(t, sys, 2, sdk.LimitRelayConnections)
	want(a, 2, 6)

	open(a)
	want(a, 2, 6)
	open(a)
	require.EqualError(t, refused(t.Context(), a), "plan limit reached: relay_connections")
	require.ErrorIs(t, refused(t.Context(), a), sdk.ErrLimitReached)
	want(b, 2, 6)
	setOrgLimits(t, sys, 0, sdk.LimitRelayConnections)
	statements.Store(0)
	statements.before = func() { setOrgLimits(t, sys, 5, sdk.LimitRelayConnections) }
	require.EqualError(t, refused(t.Context(), b), "plan limit reached: relay_connections", "0 allows none, also when raised right after it was read")
	statements.before = nil
	want(b, 5, 6)

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	require.NotErrorIs(t, refused(gone, a), sdk.ErrLimitReached, "a limit that cannot be read is not a full plan")
}

// TestServicesRelayFollowsOrgPlan: the relay of a server takes its limit from
// the source of plans, each organization its own. The plan is asked before the
// pool, so a pool that does not exist tells them apart.
func TestServicesRelayFollowsOrgPlan(t *testing.T) {
	s, src := newStage4(t, slog.New(slog.DiscardHandler)), newPlanSource()
	require.NoError(t, s.d.Plans.SetSource(src))
	a, b := dbtest.Seed(t, s.pool), dbtest.Seed(t, s.pool)
	mux := http.NewServeMux()
	mux.Handle("GET /v1/ssh/{pool_id}", clientip.Middleware(nil)(s.d.Relay.SSHHandler()))
	open := func(f dbtest.Fixture) (status int, body string) {
		p := f.Principal(f.MemberID)
		p.AuthMethod = principal.AuthMethodOAuth
		req := httptest.NewRequestWithContext(principal.With(t.Context(), p), http.MethodGet, "/v1/ssh/"+uuid.NewString(), nil)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		return res.Code, res.Body.String()
	}
	status, body := open(a)
	require.Equal(t, http.StatusNotFound, status, "positive control: %s", body)

	src.set(a.OrgID, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitRelayConnections: 0}})
	s.d.Plans.Invalidate(a.OrgID)
	status, body = open(a)
	assert.Equal(t, http.StatusTooManyRequests, status)
	assert.Equal(t, "plan limit reached: relay_connections\n", body)
	status, body = open(b)
	assert.Equal(t, http.StatusNotFound, status, "the plan of A is not the one of B: %s", body)
}

// secondOrgPool gives the second organization of client a pool with a running
// gateway and returns its id.
func (s *stack) secondOrgPool(t *testing.T, client *http.Client) string {
	t.Helper()
	gws := werbotv1connect.NewGatewayServiceClient(client, s.url)
	made, err := gws.CreateGateway(t.Context(), connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "gw"}))
	require.NoError(t, err)
	id := made.Msg.GetGateway().GetId()
	token, err := gws.CreateJoinToken(t.Context(), connect.NewRequest(&werbotv1.CreateJoinTokenRequest{GatewayId: id, MaxUses: 1}))
	require.NoError(t, err)
	_, _, err = s.startGateway(t, token.Msg.GetToken())
	require.NoError(t, err)
	return id
}

// TestRelayConnectionLimit: with 10 SSH connections of A open through the
// relay and a limit of 10 the 11th is refused, and the CLI says why; it opens
// once another one has closed. A limit below the use leaves the open ones
// alone, and B is not held back.
func TestRelayConnectionLimit(t *testing.T) {
	const text = "plan limit reached: relay connections of the organization"
	s, _ := startStackEnv(t, func(string) map[string]string { return map[string]string{"WERBOT_TRUSTED_PROXIES": "127.0.0.1/32"} })
	s.addResource(t, "srv", "ssh")
	c := s.newRelayCLI(t)
	second := s.secondOrgClient(t)
	poolB := s.secondOrgPool(t, second)
	limitA := func(n int64) {
		t.Helper()
		_, err := s.sys.Exec(t.Context(), `INSERT INTO org_limit (org_id, "limit", value, set_by) SELECT org_id, $1, $2, 'test' FROM gateway WHERE id = $3
			ON CONFLICT (org_id, "limit") DO UPDATE SET value = excluded.value`, string(sdk.LimitRelayConnections), n, s.gatewayID)
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { out, err := c.exec(); return err == nil && out == "hi\n" }, settle, 200*time.Millisecond)

	limitA(10)
	var open []*gossh.Client
	dial := func() error {
		client, err := c.dial(c.check)
		if err == nil {
			t.Cleanup(func() { _ = client.Close() })
			open = append(open, client)
		}
		return err
	}
	require.Eventually(t, func() bool { return dial() == nil }, settle, 50*time.Millisecond, "the connection of exec has ended")
	for range 9 {
		require.NoError(t, dial())
	}
	console := openConsole(t, open[1])
	console.echoes("one")
	require.ErrorContains(t, dial(), text)
	_, status, body := relayOpen(t, c.ep.HTTPClient, s.url, s.gatewayID.String(), "")
	assert.Equal(t, http.StatusTooManyRequests, status)
	assert.Equal(t, "plan limit reached: relay_connections\n", body)
	_, status, body = relayOpen(t, second, s.url, poolB, "")
	assert.Equal(t, http.StatusSwitchingProtocols, status, "B: %s", body)

	require.NoError(t, open[0].Close())
	require.Eventually(t, func() bool { return dial() == nil }, settle, 50*time.Millisecond, "a place is free again")
	require.ErrorContains(t, dial(), text)

	limitA(1)
	require.ErrorContains(t, dial(), text)
	console.echoes("two")
	for _, client := range open[1:] {
		out, err := run(client, "echo hi")
		require.NoError(t, err, "an open connection over the limit")
		assert.Equal(t, "hi\n", out)
	}
}
