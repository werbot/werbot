package tunnel

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

const adminMarker = "admin-pw-marker"

// reqFake is Requirements answering required and admin, an instance
// running running and the admin credential admin; it counts the reads.
type reqFake struct {
	mu                       sync.Mutex
	required, admin, running []string
	err                      error
	queries                  []sdk.RequirementQuery
	moduleReads, adminReads  int
	secret                   Secret
	secretErr                error
}

func (r *reqFake) Require(_ context.Context, q sdk.RequirementQuery) (required, admin []string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries = append(r.queries, q)
	return r.required, r.admin, r.err
}

func (r *reqFake) InstanceModules(context.Context, uuid.UUID, uuid.UUID) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.moduleReads++
	return r.running, nil
}

func (r *reqFake) AdminCredential(context.Context, uuid.UUID, uuid.UUID) (Secret, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.adminReads++
	return r.secret, r.secretErr
}

// reqRig is a handler of an owned postgres resource with the requirements
// r and a log in logs.
type reqRig struct {
	f    *fake
	r    *reqFake
	h    *Handler
	ctx  context.Context
	g    Gateway
	logs *bytes.Buffer
}

func newReqRig(r *reqFake) reqRig {
	f := newFake()
	f.owned, f.ownedType, f.secret = true, "postgres", Secret{Kind: "password", Value: []byte("primary")}
	d := f.deps()
	d.Requirements = r
	h, gctx, g := handlerFor(d)
	var logs bytes.Buffer
	h.log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return reqRig{f: f, r: r, h: h, ctx: gctx, g: g, logs: &logs}
}

func (rig reqRig) start(agentRun string) (*gatewayv1.StartSessionResponse, error) {
	res, err := rig.h.StartSession(rig.ctx, connect.NewRequest(&gatewayv1.StartSessionRequest{UserId: uuid.NewString(),
		ResourceId: uuid.NewString(), ClientIp: "10.1.2.3", Kind: "stream", Target: "db:5432", AgentRunId: agentRun}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// counts is (Reveal calls, session rows started).
func (rig reqRig) counts() (reveals, starts int) {
	rig.f.with(func(f *fake) { reveals, starts = f.reveals, len(f.starts) })
	return reveals, starts
}

func TestStartSessionRequiresModule(t *testing.T) {
	rig := newReqRig(&reqFake{required: []string{"dyncreds"}, running: []string{"dyncreds", "secrets"}})
	got, err := rig.start("")
	require.NoError(t, err, "positive control: the instance runs the module")
	assert.Equal(t, []string{"dyncreds"}, got.GetRequiredModules())
	q := rig.r.queries[0]
	assert.Equal(t, rig.g.OrgID, q.OrgID)
	require.NotNil(t, q.UserID)
	assert.False(t, q.Agent)

	rig.r.running = []string{"secrets"}
	_, err = rig.start("")
	wantCode(t, err, connect.CodeUnavailable, "required module not available in pool")
	reveals, starts := rig.counts()
	assert.Equal(t, 1, reveals, "a refused session reveals nothing")
	assert.Equal(t, 1, starts, "and records no session")
}

func TestRequirementErrorFailsClosed(t *testing.T) {
	rig := newReqRig(&reqFake{err: errors.New("settings unavailable")})
	_, err := rig.start("")
	wantCode(t, err, connect.CodeUnavailable, "module check failed")
	reveals, starts := rig.counts()
	assert.Zero(t, reveals)
	assert.Zero(t, starts)
	assert.Zero(t, rig.r.moduleReads)
}

func TestStartSessionNoRequirementsNoQueries(t *testing.T) {
	rig := newReqRig(&reqFake{running: []string{"dyncreds"}})
	got, err := rig.start("")
	require.NoError(t, err)
	assert.Empty(t, got.GetRequiredModules())
	assert.Nil(t, got.GetAdminCredential())
	assert.Len(t, rig.r.queries, 1, "the requirements are asked")
	assert.Zero(t, rig.r.moduleReads, "the instance's modules are not read")
	assert.Zero(t, rig.r.adminReads)
}

func TestAdminCredentialOnlyToModuleInstance(t *testing.T) {
	admin := Secret{Kind: "password", Value: []byte(adminMarker), Username: "wb_admin"}
	rig := newReqRig(&reqFake{required: []string{"dyncreds"}, admin: []string{"dyncreds"}, running: []string{"dyncreds"}, secret: admin})
	got, err := rig.start("")
	require.NoError(t, err)
	c := got.GetAdminCredential()
	require.NotNil(t, c, "positive control: the module runs here and asked for it")
	assert.Equal(t, "password", c.GetKind())
	assert.Equal(t, adminMarker, string(c.GetValue()))
	assert.Equal(t, "wb_admin", c.GetUsername())

	rig.r.required, rig.r.running = nil, []string{"secrets"}
	got, err = rig.start("")
	require.NoError(t, err)
	assert.Nil(t, got.GetAdminCredential(), "the module does not run on the instance")
	assert.Equal(t, 1, rig.r.adminReads)

	rig.r.admin, rig.r.running = []string{"dyncreds"}, []string{"dyncreds"}
	rig.r.required, rig.r.secretErr = nil, apperr.ErrNotFound
	got, err = rig.start("")
	require.NoError(t, err)
	assert.Nil(t, got.GetAdminCredential(), "no admin credential set")

	rig.r.secretErr = errors.New("box unavailable")
	_, starts := rig.counts()
	_, err = rig.start("")
	require.Error(t, err)
	_, after := rig.counts()
	assert.Equal(t, starts, after, "a failed admin reveal records no session")
	assert.NotContains(t, rig.logs.String(), adminMarker)
}

// TestAgentDynamicUsersNeedVerifiedReadonly: an agent's session asks the
// requirements as an agent, and an unverified agent credential refuses it
// before the admin credential is read or a session recorded.
func TestAgentDynamicUsersNeedVerifiedReadonly(t *testing.T) {
	admin := Secret{Kind: "password", Value: []byte(adminMarker), Username: "wb_admin"}
	rig := newReqRig(&reqFake{required: []string{"dyncreds"}, admin: []string{"dyncreds"}, running: []string{"dyncreds"}, secret: admin})
	rig.f.with(func(f *fake) {
		f.revealErr = connect.NewError(connect.CodeFailedPrecondition, errors.New("agent credential not verified"))
	})
	_, err := rig.start(uuid.NewString())
	wantCode(t, err, connect.CodeFailedPrecondition, "agent credential not verified")
	assert.True(t, rig.r.queries[0].Agent)
	assert.Zero(t, rig.r.adminReads)
	_, starts := rig.counts()
	assert.Zero(t, starts)

	rig.f.with(func(f *fake) { f.revealErr = nil })
	got, err := rig.start(uuid.NewString())
	require.NoError(t, err, "verified: the agent's session opens")
	assert.Equal(t, adminMarker, string(got.GetAdminCredential().GetValue()))
}
