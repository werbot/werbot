package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/tlsca"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tunnel"
)

// oneGateway takes every caller for the instance g.
type oneGateway struct {
	tunnel.Gateways
	g tunnel.Gateway
}

func (o oneGateway) Authenticate(_ context.Context, _, _ uuid.UUID, serial string) (tunnel.Gateway, error) {
	g := o.g
	g.CertSerial = serial
	return g, nil
}

// client is an instance of the first pool of f, over the tunnel of the stage.
func (s agentStage) client(t *testing.T, f dbtest.Fixture) gatewayv1connect.TunnelServiceClient {
	t.Helper()
	d := s.d
	d.Gateways = oneGateway{d.Gateways, tunnel.Gateway{ID: f.GatewayID, InstanceID: f.InstanceID, OrgID: f.OrgID}}
	mux := http.NewServeMux()
	tunnel.New(d, tunnel.NewHub()).Mount(mux)
	srv := httptest.NewUnstartedServer(mux)
	var err error
	srv.TLS, err = s.stage4.d.CA.ServerTLS([]string{"127.0.0.1"})
	require.NoError(t, err)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	key, csr := newCSR(t)
	cert, err := s.stage4.d.CA.IssueClient(csr, tlsca.GatewayCN(f.GatewayID, f.InstanceID), time.Hour)
	require.NoError(t, err)
	c, _ := tunnelClient(t, srv.URL, s.stage4.d.CA.RootPEM(), withCert(t, key, cert))
	return c
}

func signInWith(key string) *connect.Request[gatewayv1.AuthenticateUserRequest] {
	return connect.NewRequest(&gatewayv1.AuthenticateUserRequest{ClientIp: "10.0.0.1",
		By: &gatewayv1.AuthenticateUserRequest_FingerprintSha256{FingerprintSha256: key}})
}

func execOf(f dbtest.Fixture, user uuid.UUID, run string) *connect.Request[gatewayv1.StartSessionRequest] {
	return connect.NewRequest(&gatewayv1.StartSessionRequest{UserId: user.String(), ResourceId: f.ResourceID.String(),
		ClientIp: "10.0.0.1", Kind: "exec", Command: "ls", AgentRunId: run})
}

// sshKey gives user of org a key and returns its fingerprint.
func (s agentStage) sshKey(t *testing.T, user uuid.UUID) string {
	t.Helper()
	fp := "SHA256:" + user.String()
	s.exec(t, "INSERT INTO user_ssh_key (user_id, name, public_key, fingerprint_sha256) VALUES ($1, 'k', 'k', $2)", user, fp)
	return fp
}

// A sign-in or a start that gets no place for its reads is told to try again: it leaves no
// session, no event and no count of the agent, in no organization.
func TestBusyReadsLeaveNothing(t *testing.T) {
	s := newAgentStage(t)
	b := dbtest.Seed(t, s.pool)
	fp := s.sshKey(t, s.f.MemberID)
	_, run := s.run(t, s.f.MemberID, "a1", 10)
	require.NotNil(t, s.d.Reads, "the places of its pool")
	s.d.Reads = dbx.NewPlaces(1, 1, 1, 1)
	c := s.client(t, s.f)
	_, err := c.AuthenticateUser(t.Context(), signInWith(fp))
	require.NoError(t, err, "control")
	_, err = c.StartSession(t.Context(), execOf(s.f, s.f.MemberID, run.String()))
	require.NoError(t, err, "control")

	count := func() []map[string]int {
		return []map[string]int{dbtest.Rows(t, s.pool, s.f.OrgID), dbtest.Rows(t, s.pool, b.OrgID)}
	}
	agent := func() (row string) {
		require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT r::text || a::text FROM agent_run r JOIN agent a ON a.id = r.agent_id WHERE r.id = $1", run).Scan(&row))
		return row
	}
	before, agentBefore := count(), agent()
	end := make(chan struct{})
	held := make(chan struct{})
	go func() { _ = s.d.Reads.Do(context.Background(), nil, func() error { close(held); <-end; return nil }) }()
	<-held
	var calls sync.WaitGroup
	for name, call := range map[string]func() error{
		"sign-in": func() error { _, err := c.AuthenticateUser(t.Context(), signInWith(fp)); return err },
		"start":   func() error { _, err := c.StartSession(t.Context(), execOf(s.f, s.f.MemberID, "")); return err },
		"start of an agent": func() error {
			_, err := c.StartSession(t.Context(), execOf(s.f, s.f.MemberID, run.String()))
			return err
		},
	} {
		calls.Go(func() {
			err := call()
			assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), name)
			assert.ErrorContains(t, err, "try again later", name)
		})
	}
	calls.Wait()
	close(end)
	assert.Equal(t, before, count())
	assert.Equal(t, agentBefore, agent())
}

// With the smallest pool all others may hold three of the four connections: an access
// request, an emergency one and a change of a member that wait. The wait for the last one ends:
// beside many sign-ins with unknown keys and many starts, a member signs in and starts a
// session, and an owner ends an access. It does not show what the shares are for: without
// them this wait ends too.
func TestReadsShareLastConnection(t *testing.T) {
	const pool, slow = 4, 5 * time.Second
	all, _ := dbtest.New(t)
	cfg := all.Config()
	cfg.MaxConns = pool
	small, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(small.Close)
	s := agentStageOf(t, small)
	b := dbtest.Seed(t, all)
	s.f.OnlineInstance(t, all, s.f.InstanceID, "ssh", session.RecheckCapability)
	fp := s.sshKey(t, s.f.MemberID)
	c := s.client(t, s.f)
	_, err = c.AuthenticateUser(t.Context(), signInWith(fp))
	require.NoError(t, err)
	before := dbtest.Rows(t, all, b.OrgID)
	for range pool - 1 {
		conn, err := small.Acquire(t.Context())
		require.NoError(t, err)
		t.Cleanup(conn.Release)
	}

	ctx, stop := context.WithCancel(t.Context())
	var flood sync.WaitGroup
	var read atomic.Int64
	for i := range 200 {
		flood.Go(func() {
			for ctx.Err() == nil {
				if i%2 == 0 {
					_, _ = c.AuthenticateUser(ctx, signInWith("SHA256:"+uuid.NewString()))
				} else {
					_, _ = c.StartSession(ctx, execOf(s.f, s.f.OtherMemberID, ""))
				}
				read.Add(1)
			}
		})
	}
	require.Eventually(t, func() bool { return read.Load() > 200 }, 30*time.Second, time.Millisecond)
	for i := range 10 {
		begin := time.Now()
		_, err := c.AuthenticateUser(t.Context(), signInWith(fp))
		require.NoError(t, err, i)
		_, err = c.StartSession(t.Context(), execOf(s.f, s.f.MemberID, ""))
		require.NoError(t, err, i)
		assert.Less(t, time.Since(begin), slow, "a sign-in and a start")
		begin = time.Now()
		require.NoError(t, dbx.InOrg(t.Context(), small, s.f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
			return s.stage4.d.Identity.RevokeSessions(t.Context(), tx, s.f.OrgID, s.f.AdminID, identity.ReasonIdP)
		}))
		assert.Less(t, time.Since(begin), slow, "an end")
	}
	stop()
	flood.Wait()
	assert.Equal(t, before, dbtest.Rows(t, all, b.OrgID))
}

// Only an mcp resource gets its credential from outside the database.
func TestAsksOutside(t *testing.T) {
	var outside []string
	for _, c := range connector.Types() {
		if (tunnelCredentials{}).AsksOutside(c.Name) {
			outside = append(outside, c.Name)
		}
	}
	assert.Equal(t, []string{"mcp"}, slices.Compact(outside))
}
