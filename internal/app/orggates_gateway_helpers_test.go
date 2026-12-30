package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	hostmodules "github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/sdk"
)

// planReach is how soon a plan change reaches a connected gateway.
const planReach = 5 * time.Second

// gateModule is the module "gate" (dynamic_db_users) with a snapshot part, the
// gateway call gate.echo and a requirement of itself for every session. It
// counts by organization how often each of them ran.
type gateModule struct {
	mu                   sync.Mutex
	built, called, asked map[uuid.UUID]int
}

func newGateModule() *gateModule {
	return &gateModule{built: map[uuid.UUID]int{}, called: map[uuid.UUID]int{}, asked: map[uuid.UUID]int{}}
}

func (g *gateModule) add(m map[uuid.UUID]int, org uuid.UUID) {
	g.mu.Lock()
	defer g.mu.Unlock()
	m[org]++
}

func (g *gateModule) count(m map[uuid.UUID]int, org uuid.UUID) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return m[org]
}

func (g *gateModule) Name() string         { return "gate" }
func (g *gateModule) Feature() sdk.Feature { return sdk.FeatureDynamicDBUsers }

func (g *gateModule) Build(_ context.Context, _ pgx.Tx, org, _ uuid.UUID) ([]byte, error) {
	g.add(g.built, org)
	return []byte("part of " + org.String()), nil
}

func (g *gateModule) Require(_ context.Context, q sdk.RequirementQuery) (sdk.Requirement, error) {
	g.add(g.asked, q.OrgID)
	return sdk.Requirement{Required: true}, nil
}

func (g *gateModule) module() sdk.Module {
	return sdk.Module{Name: "gate", Features: []sdk.Feature{sdk.FeatureDynamicDBUsers}, Init: func(_ context.Context, h sdk.Host) error {
		h.AddSnapshotPart(g)
		h.AddSessionRequirement(g)
		h.HandleGatewayCall("gate.echo", func(_ context.Context, gw sdk.GatewayCaller, req []byte) ([]byte, error) {
			g.add(g.called, gw.OrgID)
			return req, nil
		})
		return nil
	}}
}

// edge is an organization with a pool of three echo resources and one
// connected gateway instance; got are the snapshots of its only stream.
type edge struct {
	org, user uuid.UUID
	resource  string
	gw        enrolled
	mu        sync.Mutex
	got       []*gatewayv1.Snapshot
	ended     error
}

// last is the newest snapshot, nil before the first or once the stream ended.
func (e *edge) last() *gatewayv1.Snapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.got) == 0 || e.ended != nil {
		return nil
	}
	return e.got[len(e.got)-1]
}

// waitGrants waits until the newest snapshot carries exactly grants, and the
// part of the module gate only if gated.
func (e *edge) waitGrants(t *testing.T, grants map[string]*gatewayv1.Grant, gated bool, msg string) *gatewayv1.Snapshot {
	t.Helper()
	parts := map[string][]byte{}
	if gated {
		parts["gate"] = []byte("part of " + e.org.String())
	}
	var snap *gatewayv1.Snapshot
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		snap = e.last()
		require.NotNil(c, snap, "the stream is open")
		assert.True(c, proto.Equal(&gatewayv1.LicenseGrants{Grants: grants}, &gatewayv1.LicenseGrants{Grants: snap.GetLicense().GetGrants()}), "grants: %v", snap.GetLicense())
		assert.True(c, proto.Equal(&gatewayv1.Snapshot{ModuleParts: parts}, &gatewayv1.Snapshot{ModuleParts: snap.GetModuleParts()}), "parts: %v", snap.GetModuleParts())
	}, planReach, 20*time.Millisecond, msg)
	return snap
}

func (e *edge) call(t *testing.T) error {
	t.Helper()
	_, err := e.gw.client.ModuleCall(t.Context(), connect.NewRequest(&gatewayv1.ModuleCallRequest{Method: "gate.echo"}))
	return err
}

func (e *edge) startSession(t *testing.T) (*gatewayv1.StartSessionResponse, error) {
	t.Helper()
	res, err := e.gw.client.StartSession(t.Context(), connect.NewRequest(&gatewayv1.StartSessionRequest{
		UserId: e.user.String(), ResourceId: e.resource, ClientIp: "10.0.0.1", Kind: "stream"}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// connect opens the stream of e; the instance runs modules.
func (e *edge) connect(t *testing.T, modules ...string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	st := e.gw.client.Connect(ctx)
	require.NoError(t, st.Send(&gatewayv1.ConnectRequest{Msg: &gatewayv1.ConnectRequest_Heartbeat{
		Heartbeat: &gatewayv1.Heartbeat{Version: "test", Modules: modules}}}))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			m, err := st.Receive()
			e.mu.Lock()
			if err != nil {
				e.ended = err
			} else if s := m.GetSnapshot(); s != nil {
				e.got = append(e.got, s)
			}
			e.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = st.CloseRequest() // a canceled stream alone blocks Receive until the server ends it
		cancel()
		<-done
	})
}

// flakySource is a planSource that can be down; it counts the questions it
// failed by organization.
type flakySource struct {
	*planSource
	down   atomic.Bool
	mu     sync.Mutex
	missed map[uuid.UUID]int
}

func newFlakySource() *flakySource {
	return &flakySource{planSource: newPlanSource(), missed: map[uuid.UUID]int{}}
}

func (s *flakySource) Plan(ctx context.Context, orgID uuid.UUID) (sdk.Plan, error) {
	if !s.down.Load() {
		return s.planSource.Plan(ctx, orgID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.missed[orgID]++
	return sdk.Plan{}, errors.New("source down")
}

func (s *flakySource) failed(orgID uuid.UUID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.missed[orgID]
}

// gateRig is one server, licensed for dynamic_db_users and saml, with the
// module gate and the gateways of two organizations: the plan of A has
// dynamic_db_users, the plan of B saml.
type gateRig struct {
	pool, sys *pgxpool.Pool
	src       *flakySource
	mod       *gateModule
	a, b      *edge
}

var (
	gateFull   = &gatewayv1.Grant{Enforce: true, Configure: true}
	gateGrants = map[string]*gatewayv1.Grant{"dynamic_db_users": gateFull}
	samlGrants = map[string]*gatewayv1.Grant{"saml": gateFull}
	gatePlan   = sdk.Plan{Features: []sdk.Feature{sdk.FeatureDynamicDBUsers}}
	samlPlan   = sdk.Plan{Features: []sdk.Feature{sdk.FeatureSAML}}
)

func startGateRig(t *testing.T) *gateRig {
	t.Helper()
	pool, _ := dbtest.New(t)
	logger := slog.New(slog.DiscardHandler)
	r := &gateRig{pool: pool, sys: dbtest.SystemPool(t, pool), src: newFlakySource(), mod: newGateModule()}
	storeLicense(t, pool, []string{"dynamic_db_users", "saml"}, time.Now().AddDate(1, 0, 0))
	s := stage4Of(t, pool, logger)
	tokens := map[*edge]string{}
	for e, plan := range map[**edge]sdk.Plan{&r.a: gatePlan, &r.b: samlPlan} {
		ctx, org, user := s.org(t, "owner")
		gw, resources := s.gatewayPool(ctx, t, user)
		_, token, _, err := s.d.Gateways.CreateJoinToken(ctx, gw, 0, 0)
		require.NoError(t, err)
		*e = &edge{org: org, user: user, resource: resources[0]}
		tokens[*e] = token
		r.src.set(org, plan)
	}
	httpAddr := freeAddr(t)
	cloud := sdk.Module{Name: "cloud", Init: func(_ context.Context, h sdk.Host) error { h.AddOrgPlans(r.src); return nil }}
	startServeKeys(t, config.Config{HTTPAddr: httpAddr, PublicURL: "http://" + httpAddr, WebEmbedded: true}, pool,
		[]sdk.Module{cloud, r.mod.module()}, fstest.MapFS{}, logger, testLicenseKeys)
	for e, token := range tokens {
		e.gw = enroll(t, werbotv1connect.NewGatewayEnrollServiceClient(http.DefaultClient, "http://"+httpAddr), token)
	}
	r.a.connect(t, "gate")
	r.b.connect(t)
	r.a.waitGrants(t, gateGrants, true, "the plan of A")
	r.b.waitGrants(t, samlGrants, false, "the plan of B")
	return r
}

// change gives org the plan p and tells the server.
func (r *gateRig) change(t *testing.T, org uuid.UUID, p sdk.Plan) {
	t.Helper()
	r.src.set(org, p)
	r.notify(t, pgnotify.OrgPlanChanged, org)
}

func (r *gateRig) notify(t *testing.T, channel string, org uuid.UUID) {
	t.Helper()
	_, err := r.sys.Exec(t.Context(), "SELECT pg_notify($1, $2)", channel, org.String())
	require.NoError(t, err)
}

// withLicenseHost gives the services of s the module host of mods with the
// license and the plans of s.
func withLicenseHost(t *testing.T, s stage4, mods ...sdk.Module) {
	t.Helper()
	h := hostmodules.New(hostmodules.Config{Pool: s.pool, Metrics: metrics.NewRegistry(), Logger: slog.New(slog.DiscardHandler),
		Mutating: map[string]bool{}, Grant: s.d.Licenses.Grant, Plans: s.d.Plans}, mods)
	require.NoError(t, h.Init(t.Context(), http.NewServeMux(), nil))
	s.d.modules = h
}
