package tunnel

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// TestStartSessionTellsAccessLeft: the answer has the time that is left of a support
// access, and no field at all for a regular member.
func TestStartSessionTellsAccessLeft(t *testing.T) {
	b := newBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	b.f.with(func(f *fake) {
		f.owned, f.ownedType, f.secret = true, "ssh", Secret{Kind: "password", Value: []byte("pw")}
	})
	start := func() *gatewayv1.StartSessionResponse {
		t.Helper()
		res, err := g.client.StartSession(ctx, connect.NewRequest(&gatewayv1.StartSessionRequest{
			UserId: uuid.NewString(), ResourceId: uuid.NewString(), ClientIp: "10.1.2.3", Kind: "terminal"}))
		require.NoError(t, err)
		return res.Msg
	}
	assert.Nil(t, start().GetAccessLeft())
	b.f.with(func(f *fake) { f.accessLeft = 90 * time.Second })
	res := start()
	require.NotNil(t, res.GetAccessLeft())
	assert.Equal(t, 90*time.Second, res.GetAccessLeft().AsDuration())
}

// TestEndSessionSupportAccess: the server takes the reason of a gateway that ended a
// session with the access.
func TestEndSessionSupportAccess(t *testing.T) {
	b := newBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	id := uuid.New()
	_, err := g.client.EndSession(ctx, connect.NewRequest(&gatewayv1.EndSessionRequest{SessionId: id.String(), Reason: "support_access"}))
	require.NoError(t, err)
	b.f.with(func(f *fake) {
		require.Len(t, f.ends, 1)
		assert.Equal(t, "support_access", f.ends[0].reason)
	})
}

// TestReportsNameTheirSession: the reports about a host key and about mcp tools take
// the mark from the session they name, which must be one of the calling instance, its
// organization and the resource; any other refuses the report. Without a session, as an
// older gateway sends it, the report has no mark.
func TestReportsNameTheirSession(t *testing.T) {
	tools := &mcpToolsFake{}
	b := newBenchTLS(t, nil, nil, func(d *Deps) { d.MCPTools = tools })
	pool := uuid.New()
	g, neighbour, foreign := b.instance(t, b.org, pool), b.instance(t, b.org, pool), b.instance(t, uuid.New(), uuid.New())
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	key, err := gossh.NewPublicKey(pub)
	require.NoError(t, err)

	res, otherRes, request := uuid.New(), uuid.New(), uuid.New()
	ofSupport, ofMember := uuid.New(), uuid.New()
	b.f.with(func(f *fake) {
		f.owned = true
		f.support = map[[4]uuid.UUID]*uuid.UUID{
			{b.org, g.InstanceID, res, ofSupport}: &request,
			{b.org, g.InstanceID, res, ofMember}:  nil,
		}
	})
	reports := map[string]func(from *gw, resource uuid.UUID, session string) error{
		"host key": func(from *gw, resource uuid.UUID, session string) error {
			_, err := from.client.PinHostKey(ctx, connect.NewRequest(&gatewayv1.PinHostKeyRequest{ResourceId: resource.String(),
				PublicKey: key.Marshal(), Alg: key.Type(), SessionId: session}))
			return err
		},
		"mcp tools": func(from *gw, resource uuid.UUID, session string) error {
			_, err := from.client.ReportMCPTools(ctx, connect.NewRequest(&gatewayv1.ReportMCPToolsRequest{ResourceId: resource.String(),
				Tools: []*gatewayv1.MCPTool{mcpTool("search")}, SessionId: session}))
			return err
		},
	}
	marks := map[string]func() []*uuid.UUID{
		"host key": func() (out []*uuid.UUID) { b.f.with(func(f *fake) { out = append(out, f.pinSupport...) }); return out },
		"mcp tools": func() (out []*uuid.UUID) {
			tools.mu.Lock()
			defer tools.mu.Unlock()
			for _, r := range tools.reports {
				out = append(out, r.support)
			}
			return out
		},
	}
	for name, report := range reports {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, report(g, res, ofSupport.String()))
			require.NoError(t, report(g, res, ofMember.String()))
			require.NoError(t, report(g, res, ""))
			assert.Equal(t, []*uuid.UUID{&request, nil, nil}, marks[name]())

			wantCode(t, report(neighbour, res, ofSupport.String()), connect.CodeNotFound, "")
			wantCode(t, report(foreign, res, ofSupport.String()), connect.CodeNotFound, "")
			wantCode(t, report(g, otherRes, ofSupport.String()), connect.CodeNotFound, "")
			wantCode(t, report(g, res, uuid.NewString()), connect.CodeNotFound, "")
			wantCode(t, report(g, res, "x"), connect.CodeInvalidArgument, "")
			assert.Len(t, marks[name](), 3, "a refused report changes nothing")
		})
	}
}

// SessionSupport answers support for the sessions of f.support, by instance,
// resource and id.
func (f *fake) SessionSupport(_ context.Context, orgID, instanceID, resourceID, id uuid.UUID) (*uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	request, ok := f.support[[4]uuid.UUID{orgID, instanceID, resourceID, id}]
	if !ok {
		return nil, apperr.ErrNotFound
	}
	return request, nil
}

func (f *fake) PinHostKey(_ context.Context, _, _ uuid.UUID, key gossh.PublicKey, support *uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pinErr != nil {
		return f.pinErr
	}
	f.pinned, f.pinSupport = append(f.pinned, key), append(f.pinSupport, support)
	return nil
}

// TestStartChildTellsAccessLeft: so has the answer for a child.
func TestStartChildTellsAccessLeft(t *testing.T) {
	rig := newChildRig(&reqFake{}, nil)
	got, err := rig.start(same)
	require.NoError(t, err)
	assert.Nil(t, got.GetAccessLeft())
	rig.f.with(func(f *fake) { f.accessLeft = 90 * time.Second })
	got, err = rig.start(same)
	require.NoError(t, err)
	require.NotNil(t, got.GetAccessLeft())
	assert.Equal(t, 90*time.Second, got.GetAccessLeft().AsDuration())
}
