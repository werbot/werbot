package tunnel

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// ParentRun knows no parent in the shared fake; tests of children use parentFake.
func (f *fake) ParentRun(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) (*uuid.UUID, error) {
	return nil, apperr.ErrNotFound
}

// parentFake is the fake with one open parent session of the agent run run.
type parentFake struct {
	*fake
	parent [5]uuid.UUID // organization, instance, user, resource, id
	run    *uuid.UUID
}

func (f parentFake) ParentRun(_ context.Context, orgID, instanceID, userID, resourceID, id uuid.UUID) (*uuid.UUID, error) {
	if f.parent != [5]uuid.UUID{orgID, instanceID, userID, resourceID, id} {
		return nil, apperr.ErrNotFound
	}
	return f.run, nil
}

// childRig is a reqRig whose Sessions know one parent, and the child start of it.
type childRig struct {
	reqRig
	begun *beginIngest
	req   *gatewayv1.StartSessionRequest
}

func newChildRig(r *reqFake, run *uuid.UUID) childRig {
	rig := childRig{reqRig: newReqRig(r)}
	user, res, parent := uuid.New(), uuid.New(), uuid.New()
	rig.h.d.Sessions = parentFake{fake: rig.f, parent: [5]uuid.UUID{rig.g.OrgID, rig.g.InstanceID, user, res, parent}, run: run}
	rig.begun = &beginIngest{fakeIngest: &rig.f.ingest}
	rig.h.d.Recordings = rig.begun
	rig.req = &gatewayv1.StartSessionRequest{UserId: user.String(), ResourceId: res.String(), ClientIp: "10.1.2.3",
		Kind: "exec", Target: "apps/web", Command: "ls", ParentSessionId: parent.String()}
	return rig
}

func (rig childRig) start(edit func(*gatewayv1.StartSessionRequest)) (*gatewayv1.StartSessionResponse, error) {
	edit(rig.req)
	res, err := rig.h.StartSession(rig.ctx, connect.NewRequest(rig.req))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func same(*gatewayv1.StartSessionRequest) {}

// A child start reveals no credential, neither the primary nor the admin one;
// it is recorded and names the modules it requires like any session.
func TestStartChildRevealsNothing(t *testing.T) {
	rig := newChildRig(&reqFake{required: []string{"dyncreds"}, admin: []string{"dyncreds"}, running: []string{"dyncreds"},
		secret: Secret{Kind: "password", Value: []byte(adminMarker)}}, nil)
	parent := rig.req.GetParentSessionId()
	got, err := rig.start(func(m *gatewayv1.StartSessionRequest) { m.ParentSessionId = "" })
	require.NoError(t, err)
	require.NotNil(t, got.GetCredential(), "positive control: a session without a parent gets its credentials")
	require.NotNil(t, got.GetAdminCredential())
	reveals, _ := rig.counts()
	require.Equal(t, [2]int{1, 1}, [2]int{reveals, rig.r.adminReads})

	got, err = rig.start(func(m *gatewayv1.StartSessionRequest) { m.ParentSessionId = parent })
	require.NoError(t, err)
	assert.Equal(t, rig.f.sessionID.String(), got.GetSessionId())
	assert.Nil(t, got.GetCredential())
	assert.Nil(t, got.GetAdminCredential())
	assert.Equal(t, []string{"dyncreds"}, got.GetRequiredModules())
	reveals, starts := rig.counts()
	assert.Equal(t, [3]int{1, 1, 2}, [3]int{reveals, rig.r.adminReads, starts})
	assert.Len(t, rig.begun.begins, 2, "the child's recording begins")
	rig.f.with(func(f *fake) {
		assert.Nil(t, f.starts[0].ParentID)
		require.NotNil(t, f.starts[1].ParentID)
		assert.Equal(t, parent, f.starts[1].ParentID.String())
	})
}

// The agent run of a child is its parent's for the module requirements and
// the start, whatever the request names.
func TestStartChildTakesParentRun(t *testing.T) {
	run := uuid.New()
	rig := newChildRig(&reqFake{}, &run)
	_, err := rig.start(same)
	require.NoError(t, err)
	_, err = rig.start(func(m *gatewayv1.StartSessionRequest) { m.AgentRunId = uuid.NewString() })
	require.NoError(t, err)
	rig.f.with(func(f *fake) {
		require.Len(t, f.starts, 2)
		assert.Equal(t, &run, f.starts[0].AgentRunID)
		assert.Equal(t, &run, f.starts[1].AgentRunID)
	})
	assert.True(t, rig.r.queries[0].Agent)

	person := newChildRig(&reqFake{}, nil)
	_, err = person.start(func(m *gatewayv1.StartSessionRequest) { m.AgentRunId = uuid.NewString() })
	require.NoError(t, err)
	person.f.with(func(f *fake) { assert.Nil(t, f.starts[0].AgentRunID) })
	assert.False(t, person.r.queries[0].Agent)
}

// A child whose parent does not match, whose resource left the pool, whose
// module is missing or whose recording cannot begin gets no session.
func TestStartChildRefused(t *testing.T) {
	rig := newChildRig(&reqFake{}, nil)
	_, err := rig.start(same)
	require.NoError(t, err, "positive control")
	parent := rig.req.GetParentSessionId()
	_, err = rig.start(func(m *gatewayv1.StartSessionRequest) { m.ParentSessionId = uuid.NewString() })
	wantCode(t, err, connect.CodeNotFound, "")
	_, err = rig.start(func(m *gatewayv1.StartSessionRequest) { m.ParentSessionId = "x" })
	wantCode(t, err, connect.CodeInvalidArgument, "")
	rig.req.ParentSessionId = parent
	rig.f.with(func(f *fake) { f.owned = false })
	_, err = rig.start(same)
	wantCode(t, err, connect.CodePermissionDenied, "")
	rig.f.with(func(f *fake) { f.owned = true })
	rig.r.required = []string{"dyncreds"}
	_, err = rig.start(same)
	wantCode(t, err, connect.CodeUnavailable, "required module not available in pool")
	_, starts := rig.counts()
	assert.Equal(t, 1, starts, "a refusal records no session")

	rig.r.required, rig.begun.err = nil, apperr.ErrUnavailable
	_, err = rig.start(same)
	wantCode(t, err, connect.CodeUnavailable, "recording unavailable")
	rig.f.with(func(f *fake) {
		require.Len(t, f.ends, 1, "the unrecorded child ends")
		assert.Equal(t, "error", f.ends[0].reason)
	})
}

// A child whose gateway went while its recording began ends: nobody learns its id.
func TestStartChildEndsWithoutItsCaller(t *testing.T) {
	rig := newChildRig(&reqFake{}, nil)
	ctx, leave := context.WithCancel(rig.ctx)
	rig.ctx, rig.h.d.Recordings = ctx, leavingIngest{&rig.f.ingest, leave}
	_, err := rig.start(same)
	wantCode(t, err, connect.CodeUnavailable, "recording unavailable")
	rig.f.with(func(f *fake) {
		require.Len(t, f.ends, 1)
		assert.Equal(t, "error", f.ends[0].reason)
	})
}
