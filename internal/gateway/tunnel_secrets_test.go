package gateway

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
	"github.com/werbot/werbot/internal/gateway/recorder"
	"github.com/werbot/werbot/internal/gateway/secrets"
	sdksecrets "github.com/werbot/werbot/sdk/secrets"
)

// secretTunnel is a TunnelService answering the secret store calls, the
// session start with cred and EndSession, keeping their requests.
type secretTunnel struct {
	gatewayv1connect.UnimplementedTunnelServiceHandler
	cred *gatewayv1.Credential
	err  error
	jwt  *gatewayv1.IssueWorkloadJWTRequest
	auth *gatewayv1.GetSecretStoreAuthRequest
	end  *gatewayv1.EndSessionRequest
}

func (f *secretTunnel) IssueWorkloadJWT(_ context.Context, r *connect.Request[gatewayv1.IssueWorkloadJWTRequest]) (*connect.Response[gatewayv1.IssueWorkloadJWTResponse], error) {
	f.jwt = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&gatewayv1.IssueWorkloadJWTResponse{Jwt: jwtMarker, ExpiresAt: timestamppb.New(time.Unix(2000000000, 0))}), nil
}

func (f *secretTunnel) GetSecretStoreAuth(_ context.Context, r *connect.Request[gatewayv1.GetSecretStoreAuthRequest]) (*connect.Response[gatewayv1.GetSecretStoreAuthResponse], error) {
	f.auth = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&gatewayv1.GetSecretStoreAuthResponse{Secret: jwtMarker}), nil
}

func (f *secretTunnel) StartSession(context.Context, *connect.Request[gatewayv1.StartSessionRequest]) (*connect.Response[gatewayv1.StartSessionResponse], error) {
	return connect.NewResponse(&gatewayv1.StartSessionResponse{SessionId: testSessionID.String(), Credential: f.cred}), nil
}

func (f *secretTunnel) GetProbeCredential(context.Context, *connect.Request[gatewayv1.GetProbeCredentialRequest]) (*connect.Response[gatewayv1.GetProbeCredentialResponse], error) {
	return connect.NewResponse(&gatewayv1.GetProbeCredentialResponse{Credential: f.cred, Version: 2}), nil
}

func (f *secretTunnel) GetWriteCredential(context.Context, *connect.Request[gatewayv1.GetWriteCredentialRequest]) (*connect.Response[gatewayv1.GetWriteCredentialResponse], error) {
	return connect.NewResponse(&gatewayv1.GetWriteCredentialResponse{Credential: f.cred}), nil
}

func (f *secretTunnel) EndSession(_ context.Context, r *connect.Request[gatewayv1.EndSessionRequest]) (*connect.Response[gatewayv1.EndSessionResponse], error) {
	f.end = r.Msg
	return connect.NewResponse(&gatewayv1.EndSessionResponse{}), nil
}

// The tunnel asks for login material by store id and passes errors on.
func TestSecretStoreCalls(t *testing.T) {
	f := &secretTunnel{}
	c := newWriteTunnel(t, f)
	id := uuid.New()
	jwt, exp, err := c.IssueWorkloadJWT(t.Context(), id)
	require.NoError(t, err)
	if jwt != jwtMarker {
		t.Fatal("the workload JWT was not returned")
	}
	require.Equal(t, time.Unix(2000000000, 0).UTC(), exp.UTC())
	require.True(t, proto.Equal(&gatewayv1.IssueWorkloadJWTRequest{StoreId: id.String()}, f.jwt))
	secret, err := c.GetSecretStoreAuth(t.Context(), id)
	require.NoError(t, err)
	if secret != jwtMarker {
		t.Fatal("the store secret was not returned")
	}
	require.True(t, proto.Equal(&gatewayv1.GetSecretStoreAuthRequest{StoreId: id.String()}, f.auth))

	f.err = connect.NewError(connect.CodeNotFound, errors.New("no such store"))
	_, _, err = c.IssueWorkloadJWT(t.Context(), id)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = c.GetSecretStoreAuth(t.Context(), id)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

// Every credential the server hands out carries its reference: the session
// start, the write credential and the probe credential, which needs no value then.
func TestCredentialRefMapped(t *testing.T) {
	require.Equal(t, Secret{}, secretOf(nil))
	require.Equal(t, Secret{Kind: "password", Value: []byte("pw")}, secretOf(&gatewayv1.Credential{Kind: "password", Value: []byte("pw")}))

	f := &secretTunnel{cred: &gatewayv1.Credential{Kind: "password", Ref: testRef}}
	c := newWriteTunnel(t, f)
	want := Secret{Kind: "password", ref: testRef}
	st, err := c.StartSession(t.Context(), uuid.New(), uuid.New(), netip.MustParseAddr("192.0.2.1"), KindExec, "", "ls", nil, nil, startArgs{})
	require.NoError(t, err)
	require.Equal(t, want, st.Secret)
	sec, err := c.GetWriteCredential(t.Context(), testSessionID, "a", [32]byte{})
	require.NoError(t, err)
	require.Equal(t, want, sec)
	sec, version, err := c.GetProbeCredential(t.Context(), uuid.New(), 1, slotAgentReadonly)
	require.NoError(t, err, "a reference needs no value")
	require.EqualValues(t, 2, version)
	require.Equal(t, want, sec)

	f.cred = &gatewayv1.Credential{Kind: "password"}
	_, _, err = c.GetProbeCredential(t.Context(), uuid.New(), 1, slotAgentReadonly)
	require.Error(t, err, "neither value nor reference")
}

// EndSession sends the session's fetches, the version clamped to the wire type.
func TestEndSessionSendsSecretFetches(t *testing.T) {
	f := &secretTunnel{}
	c := newWriteTunnel(t, f)
	r := &recorder.SessionResult{SecretFetches: []secrets.Fetch{
		{Store: "main", Mount: "secret", Path: "app"}, {Store: "main", Mount: "kv", Path: "db", Version: 2, Error: "credential store unavailable"},
		{Store: "main", Mount: "kv", Path: "big", Version: 1 << 40},
	}}
	require.NoError(t, c.EndSession(t.Context(), testSessionID, "error", nil, r))
	require.True(t, proto.Equal(&gatewayv1.EndSessionRequest{SessionId: testSessionID.String(), Reason: "error", SecretFetches: []*gatewayv1.SecretFetch{
		{Store: "main", Mount: "secret", Path: "app"}, {Store: "main", Mount: "kv", Path: "db", Version: 2, Error: "credential store unavailable"},
		{Store: "main", Mount: "kv", Path: "big", Version: 1<<31 - 1},
	}}, f.end), f.end.String())
}

// A snapshot that compiles replaces the resolver's stores before it is
// stored; one that does not compile leaves them.
func TestSnapshotUpdatesResolverStores(t *testing.T) {
	p := newPipeline(&fakeControl{connected: true}, Config{}, slog.New(slog.DiscardHandler))
	t.Cleanup(p.stopNow)
	c := &tunnelClient{log: slog.New(slog.DiscardHandler), changed: make(chan struct{}, 1), onSnapshot: p.snapshotApplied}
	st, _ := testStore(t, valueMarker)
	resolve := func() error {
		sec, err := p.resolve(t.Context(), nil, Secret{Kind: "password", ref: testRef})
		if err == nil && !bytes.Equal(sec.Value, []byte(valueMarker)) {
			t.Fatal("not the store's value")
		}
		return err
	}
	require.ErrorIs(t, resolve(), sdksecrets.ErrNotFound, "no snapshot yet")
	require.True(t, c.apply(&gatewayv1.Snapshot{Version: "v1", SecretStores: []*gatewayv1.SecretStore{st}}))
	require.NoError(t, resolve())
	require.False(t, c.apply(&gatewayv1.Snapshot{Version: "v2", ClassRules: []*gatewayv1.ClassRule{{Pattern: "[", Classes: []string{"read"}}}}))
	require.NoError(t, resolve(), "a snapshot that does not compile keeps the stores")
	require.True(t, c.apply(&gatewayv1.Snapshot{Version: "v3"}))
	require.ErrorIs(t, resolve(), sdksecrets.ErrNotFound)
}
