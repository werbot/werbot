package app

import (
	"log/slog"
	"net/http"
	"testing"
	"testing/fstest"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// joinToken creates the pool "edge" and returns a join token of its own.
func joinToken(t *testing.T, hc *http.Client, api string) string {
	t.Helper()
	gws := werbotv1connect.NewGatewayServiceClient(hc, api)
	gw, err := gws.CreateGateway(t.Context(), connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "edge"}))
	require.NoError(t, err)
	return poolToken(t, gws, gw.Msg.GetGateway().GetId())
}

func poolToken(t *testing.T, gws werbotv1connect.GatewayServiceClient, id string) string {
	t.Helper()
	tok, err := gws.CreateJoinToken(t.Context(), connect.NewRequest(&werbotv1.CreateJoinTokenRequest{GatewayId: id, MaxUses: 1000}))
	require.NoError(t, err)
	return tok.Msg.GetToken()
}

// tryEnroll is enroll that only returns the error.
func tryEnroll(t *testing.T, c werbotv1connect.GatewayEnrollServiceClient, token string) error {
	t.Helper()
	_, csr := newCSR(t)
	_, err := c.Enroll(t.Context(), connect.NewRequest(&werbotv1.EnrollRequest{JoinToken: token, CsrDer: csr, Hostname: "gw", Version: "test"}))
	return err
}

// requireHeld expects the refusal of a held server.
func requireHeld(t *testing.T, err error) {
	t.Helper()
	var ce *connect.Error
	require.ErrorAs(t, err, &ce)
	require.Equal(t, connect.CodeUnavailable, ce.Code())
	require.Equal(t, heldText, ce.Message())
}

// gatewayState is every row of the gateways of every organization: pools, instances
// and join tokens.
func gatewayState(t *testing.T, pool *pgxpool.Pool) (rows []string) {
	t.Helper()
	r, err := dbtest.SystemPool(t, pool).Query(t.Context(), `SELECT 'instance ' || to_jsonb(x)::text FROM gateway_instance x
		UNION ALL SELECT 'token ' || to_jsonb(x)::text FROM gateway_join_token x UNION ALL SELECT 'pool ' || to_jsonb(x)::text FROM gateway x ORDER BY 1`)
	require.NoError(t, err)
	defer r.Close()
	for r.Next() {
		var row string
		require.NoError(t, r.Scan(&row))
		rows = append(rows, row)
	}
	require.NoError(t, r.Err())
	return rows
}

// renew gets gw a new certificate from the tunnel at addr.
func (gw enrolled) renew(t *testing.T, addr string) enrolled {
	t.Helper()
	key, csr := newCSR(t)
	res, err := gw.at(t, addr).RenewCertificate(t.Context(), connect.NewRequest(&gatewayv1.RenewCertificateRequest{CsrDer: csr}))
	require.NoError(t, err)
	return enrolled{key: key, res: &werbotv1.EnrollResponse{CaPem: gw.res.GetCaPem(), CertPem: string(res.Msg.GetCertPem())}}
}

// at is a client with the certificate of gw for the tunnel at addr.
func (gw enrolled) at(t *testing.T, addr string) gatewayv1connect.TunnelServiceClient {
	t.Helper()
	c, _ := tunnelClient(t, "https://"+addr, []byte(gw.res.GetCaPem()), withCert(t, gw.key, []byte(gw.res.GetCertPem())))
	return c
}

// lookUpUser is a usual call of a gateway: nobody has this login.
func lookUpUser(t *testing.T, c gatewayv1connect.TunnelServiceClient) error {
	t.Helper()
	_, err := c.AuthenticateUser(t.Context(), connect.NewRequest(&gatewayv1.AuthenticateUserRequest{
		By: &gatewayv1.AuthenticateUserRequest_Login{Login: "nobody"}, ClientIp: "10.0.0.1"}))
	return err
}

// requireRefuses expects the refusal of a held server for each kind of call.
func requireRefuses(t *testing.T, c gatewayv1connect.TunnelServiceClient) {
	t.Helper()
	conn := c.Connect(t.Context())
	_ = conn.Send(&gatewayv1.ConnectRequest{Msg: &gatewayv1.ConnectRequest_Heartbeat{Heartbeat: &gatewayv1.Heartbeat{Version: "test"}}})
	_, err := conn.Receive()
	requireHeld(t, err)
	stream := c.Stream(t.Context())
	_ = stream.Send(&gatewayv1.StreamRequest{})
	_, err = stream.Receive()
	requireHeld(t, err)
	_, csr := newCSR(t)
	_, err = c.RenewCertificate(t.Context(), connect.NewRequest(&gatewayv1.RenewCertificateRequest{CsrDer: csr}))
	requireHeld(t, err)
	requireHeld(t, lookUpUser(t, c))
}

// enrolledAt runs a usual server on pool until gw has joined and returns gw and the
// join token.
func enrolledAt(t *testing.T, pool *pgxpool.Pool) (gw enrolled, token string) {
	t.Helper()
	api, _, stop := usualServer(t, pool)
	token = joinToken(t, ownerOf(t, api), api)
	gw = enroll(t, werbotv1connect.NewGatewayEnrollServiceClient(http.DefaultClient, api), token)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(lookUpUser(t, gw.client)), "control: the gateway is in")
	gw.closeTransport()
	stop()
	return gw, token
}

// usualServer runs a server on pool that is not held.
func usualServer(t *testing.T, pool *pgxpool.Pool) (api, tunnel string, stop func()) {
	t.Helper()
	httpAddr := freeAddr(t)
	cfg := config.Config{HTTPAddr: httpAddr, PublicURL: "http://" + httpAddr, Env: "development", GatewayAddr: freeAddr(t), WebEmbedded: true}
	return "http://" + httpAddr, cfg.GatewayAddr, startServe(t, cfg, pool, nil, fstest.MapFS{}, slog.New(slog.DiscardHandler))
}

// A held server refuses every call of a gateway and changes no row, though the first
// use of a new certificate would. After the release the same gateway is in.
func TestHeldTunnelRefusesAll(t *testing.T) {
	pool, _ := dbtest.New(t)
	gw, _ := enrolledAt(t, pool)
	dbtest.Seed(t, pool) // another organization with a gateway
	_, tunnel, stop := usualServer(t, pool)
	fresh := gw.renew(t, tunnel)
	stop()
	before := gatewayState(t, pool)
	require.Len(t, before, 7, "a pool, an instance and a token, and the two pools and instances of the other organization")

	s := startHeld(t, pool, nil, nil)
	c := fresh.at(t, s.cfg.GatewayAddr)
	requireRefuses(t, c)
	assert.Equal(t, before, gatewayState(t, pool))

	s.release()
	require.Eventually(t, func() bool { return connect.CodeOf(lookUpUser(t, c)) == connect.CodeNotFound }, 10*time.Second, 50*time.Millisecond)
	assert.NotEqual(t, before, gatewayState(t, pool), "control: the first use of the certificate")
	s.stop(t)
}

// A restored database can lack an instance that joined after the backup. A held server does
// not say so, as the gateway would end its sessions; after the confirmation the server does.
func TestHeldTunnelKeepsMissingInstance(t *testing.T) {
	pool, _ := dbtest.New(t)
	gw, _ := enrolledAt(t, pool)
	_, err := dbtest.SystemPool(t, pool).Exec(t.Context(), "DELETE FROM gateway_instance")
	require.NoError(t, err)
	s := startHeld(t, pool, nil, nil)
	c := gw.at(t, s.cfg.GatewayAddr)
	requireRefuses(t, c)

	s.release()
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		assert.ErrorContains(ct, lookUpUser(t, c), "gateway instance does not exist", "control")
	}, 10*time.Second, 50*time.Millisecond)
	s.stop(t)
}

// A held server lets in its own embedded gateway only: the token of a user, also one
// of the pool "local", is refused and not spent.
func TestHeldEnroll(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	s := startHeld(t, pool, nil, func(o *serveOpts) {
		o.WithGateway, o.Getenv = true, env(map[string]string{"WERBOT_GATEWAY_SSH_ADDR": "127.0.0.1:0"})
	})
	hc := ownerOf(t, s.api)
	const embedded = "SELECT count(*) FROM gateway_instance i JOIN gateway g ON g.id = i.gateway_id WHERE g.name = 'local'"
	require.Eventually(t, func() bool { return countRows(t, sys, embedded) == 1 }, 15*time.Second, 50*time.Millisecond)
	dbtest.Seed(t, pool) // another organization
	gws := werbotv1connect.NewGatewayServiceClient(hc, s.api)
	list, err := gws.ListGateways(t.Context(), connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetGateways(), 1)
	tokens := map[string]string{"edge": joinToken(t, hc, s.api), "local": poolToken(t, gws, list.Msg.GetGateways()[0].GetId())}
	before := gatewayState(t, pool)

	enrollSvc := werbotv1connect.NewGatewayEnrollServiceClient(http.DefaultClient, s.api)
	for name, token := range tokens {
		t.Run(name, func(t *testing.T) { requireHeld(t, tryEnroll(t, enrollSvc, token)) })
	}
	requireHeld(t, tryEnroll(t, enrollSvc, "wjt_unknown.token"))
	assert.Equal(t, before, gatewayState(t, pool))

	s.release()
	for name, token := range tokens {
		require.Eventually(t, func() bool { return tryEnroll(t, enrollSvc, token) == nil }, 10*time.Second, 50*time.Millisecond, name)
	}
	require.Eventually(t, func() bool {
		return countRows(t, sys, embedded+" AND i.hostname <> 'gw' AND i.last_seen_at IS NOT NULL") == 1
	}, time.Minute, 100*time.Millisecond, "the embedded gateway connects by itself")
	s.stop(t)
}
