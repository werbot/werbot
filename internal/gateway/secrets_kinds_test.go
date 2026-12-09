package gateway

import (
	"context"
	"errors"
	"log/slog"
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

func init() { sdksecrets.Register(licensedProvider{}) }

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
