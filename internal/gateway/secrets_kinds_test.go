package gateway

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway/recorder"
	"github.com/werbot/werbot/internal/gateway/secrets"
	"github.com/werbot/werbot/sdk"
	sdksecrets "github.com/werbot/werbot/sdk/secrets"
)

func init() {
	sdksecrets.Register(licensedProvider{})
	sdksecrets.Register(batchProvider{})
}

// licensedProvider is the "gwlic" kind of the gateway tests: licensed by
// feature gwfeature, every value is valueMarker.
type licensedProvider struct{}

func (licensedProvider) Kind() string                                       { return "gwlic" }
func (licensedProvider) Scheme() string                                     { return "gwlic" }
func (licensedProvider) Feature() sdk.Feature                               { return "gwfeature" }
func (licensedProvider) ValidateRef(sdksecrets.Store, sdksecrets.Ref) error { return nil }

func (licensedProvider) AuthMethods() map[string]sdksecrets.Material {
	return map[string]sdksecrets.Material{"cert": sdksecrets.MaterialCert}
}

func (licensedProvider) ValidateStore(st sdksecrets.Store) (sdksecrets.Store, error) { return st, nil }

func (licensedProvider) Fetch(context.Context, sdksecrets.Store, sdksecrets.Ref, sdksecrets.Auth) ([]byte, error) {
	return []byte(valueMarker), nil
}

// The pipeline's resolver reads a licensed kind only with the Enforce grant
// of the applied snapshot's licence.
func TestPipelineGatesLicensedKinds(t *testing.T) {
	lic := NewLicenses()
	p := newPipeline(&fakeControl{connected: true}, Config{Licenses: lic}, slog.New(slog.DiscardHandler))
	t.Cleanup(p.stopNow)
	p.resolver.Update([]*gatewayv1.SecretStore{{Id: uuid.NewString(), Name: "main", Kind: "gwlic", AuthMethod: "cert"}})
	resolve := func() error {
		_, err := p.resolve(t.Context(), nil, Secret{Kind: "password", ref: "gwlic://main/app"})
		return err
	}
	require.ErrorIs(t, resolve(), sdksecrets.ErrUnavailable, "no licence")
	lic.Set(&gatewayv1.LicenseGrants{Grants: map[string]*gatewayv1.Grant{"gwfeature": {Enforce: true}}})
	require.NoError(t, resolve(), "an expired licence (Enforce only) still reads")
}

// certTunnel answers IssueWorkloadCert, keeping the request.
type certTunnel struct {
	secretTunnel
	cert *gatewayv1.IssueWorkloadCertRequest
}

func (f *certTunnel) IssueWorkloadCert(_ context.Context, r *connect.Request[gatewayv1.IssueWorkloadCertRequest]) (*connect.Response[gatewayv1.IssueWorkloadCertResponse], error) {
	f.cert = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&gatewayv1.IssueWorkloadCertResponse{CertPem: []byte("cert-pem"), ExpiresAt: timestamppb.New(time.Unix(2000000000, 0))}), nil
}

// The tunnel sends the store id and the CSR and passes errors on.
func TestIssueWorkloadCertCall(t *testing.T) {
	f := &certTunnel{}
	c := newWriteTunnel(t, f)
	id := uuid.New()
	certPEM, exp, err := c.IssueWorkloadCert(t.Context(), id, []byte("csr-der"))
	require.NoError(t, err)
	require.Equal(t, []byte("cert-pem"), certPEM)
	require.Equal(t, time.Unix(2000000000, 0).UTC(), exp.UTC())
	require.True(t, proto.Equal(&gatewayv1.IssueWorkloadCertRequest{StoreId: id.String(), CsrDer: []byte("csr-der")}, f.cert))

	f.err = connect.NewError(connect.CodeFailedPrecondition, errors.New("not a cert store"))
	_, _, err = c.IssueWorkloadCert(t.Context(), id, []byte("csr-der"))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
}

// EndSession sends the version id and the refetch mark of a fetch.
func TestEndSessionSendsRefetch(t *testing.T) {
	f := &secretTunnel{}
	c := newWriteTunnel(t, f)
	r := &recorder.SessionResult{SecretFetches: []secrets.Fetch{{Store: "main", Path: "app", VersionID: "v7", Refetch: true}}}
	require.NoError(t, c.EndSession(t.Context(), testSessionID, "error", nil, r))
	require.True(t, proto.Equal(&gatewayv1.EndSessionRequest{SessionId: testSessionID.String(), Reason: "error", SecretFetches: []*gatewayv1.SecretFetch{
		{Store: "main", Path: "app", VersionId: "v7", Refetch: true},
	}}, f.end), f.end.String())
}

// batchProvider is the "gwbatch" kind of the gateway tests: a core kind
// answering "<path>-pw"; FetchBatch records the refs.
type batchProvider struct{}

var gwBatches struct {
	sync.Mutex
	calls [][]sdksecrets.Ref
}

func (batchProvider) Kind() string                                       { return "gwbatch" }
func (batchProvider) Scheme() string                                     { return "gwbatch" }
func (batchProvider) Feature() sdk.Feature                               { return "" }
func (batchProvider) ValidateRef(sdksecrets.Store, sdksecrets.Ref) error { return nil }

func (batchProvider) AuthMethods() map[string]sdksecrets.Material {
	return map[string]sdksecrets.Material{"cert": sdksecrets.MaterialCert}
}

func (batchProvider) ValidateStore(st sdksecrets.Store) (sdksecrets.Store, error) { return st, nil }

func (batchProvider) Fetch(_ context.Context, _ sdksecrets.Store, r sdksecrets.Ref, _ sdksecrets.Auth) ([]byte, error) {
	return []byte(r.Path + "-pw"), nil
}

func (batchProvider) FetchBatch(_ context.Context, _ sdksecrets.Store, refs []sdksecrets.Ref, _ sdksecrets.Auth) []sdksecrets.Result {
	gwBatches.Lock()
	gwBatches.calls = append(gwBatches.calls, refs)
	gwBatches.Unlock()
	out := make([]sdksecrets.Result, len(refs))
	for i, r := range refs {
		out[i].Value = []byte(r.Path + "-pw")
	}
	return out
}

// slotControl hands out a reference per probe slot.
type slotControl struct {
	*fakeControl
	refs map[string]string
}

func (c slotControl) GetProbeCredential(_ context.Context, _ uuid.UUID, _ int64, slot string) (Secret, int64, error) {
	return Secret{Kind: "password", ref: c.refs[slot]}, 7, nil
}

// The read-only check of a ReadonlyPrimary type resolves the primary and the
// agent_readonly references in one ResolveAll: one FetchBatch with both.
func TestReadonlyProbeResolvesBothSlots(t *testing.T) {
	f := useRO(t, nil)
	ctl := slotControl{fakeControl: &fakeControl{connected: true},
		refs: map[string]string{slotAgentReadonly: "gwbatch://main/agent", slotPrimary: "gwbatch://main/primary"}}
	p := newPipeline(ctl, Config{}, slog.New(slog.DiscardHandler))
	t.Cleanup(p.stopNow)
	p.resolver.Update([]*gatewayv1.SecretStore{{Id: uuid.NewString(), Name: "main", Kind: "gwbatch", AuthMethod: "cert"}})
	gwBatches.Lock()
	gwBatches.calls = nil
	gwBatches.Unlock()
	r := rores(1, "pending", 77)
	r.Type = "rocheckp"
	p.health.readonly.run(t.Context(), r, readonlyCheckerOf(r.Type))

	gwBatches.Lock()
	calls := gwBatches.calls
	gwBatches.Unlock()
	require.Len(t, calls, 1, "one FetchBatch")
	require.Len(t, calls[0], 2)
	require.Equal(t, []string{"agent", "primary"}, []string{calls[0][0].Path, calls[0][1].Path})
	checks := f.calls()
	require.Len(t, checks, 1)
	require.Equal(t, "agent-pw", string(checks[0].agent.Value))
	require.Equal(t, "primary-pw", string(checks[0].primary.Value))
}

// A reference that does not resolve: the agent_readonly one skips the check
// (retried next pass), the primary one records error without a check.
func TestReadonlyProbeRefFailure(t *testing.T) {
	for _, tc := range []struct {
		name, agent, primary string
		recorded             bool
	}{
		{"agent", "gwbatch://gone/agent", "gwbatch://main/primary", false},
		{"primary", "gwbatch://main/agent", "gwbatch://gone/primary", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := useRO(t, nil)
			ctl := slotControl{fakeControl: &fakeControl{connected: true}, refs: map[string]string{slotAgentReadonly: tc.agent, slotPrimary: tc.primary}}
			p := newPipeline(ctl, Config{}, slog.New(slog.DiscardHandler))
			t.Cleanup(p.stopNow)
			p.resolver.Update([]*gatewayv1.SecretStore{{Id: uuid.NewString(), Name: "main", Kind: "gwbatch", AuthMethod: "cert"}})
			r := rores(1, "pending", 77)
			r.Type = "rocheckp"
			p.health.readonly.run(t.Context(), r, readonlyCheckerOf(r.Type))
			require.Empty(t, f.calls(), "no check")
			res, ok := p.health.readonly.results[r.ID]
			require.Equal(t, tc.recorded, ok)
			if ok {
				require.Equal(t, [2]string{ReadonlyError, "primary credential unavailable"}, [2]string{res.status, res.detail})
			}
		})
	}
}
