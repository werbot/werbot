package gateway

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
)

// appsTunnel answers the app calls with check, redeem and tls (nil: NotFound)
// and records the requests.
type appsTunnel struct {
	gatewayv1connect.UnimplementedTunnelServiceHandler
	mu      sync.Mutex
	check   *gatewayv1.CheckAppSessionResponse
	redeem  *gatewayv1.RedeemAppCodeResponse
	tls     *gatewayv1.GetGatewayTLSCertResponse
	checks  []*gatewayv1.CheckAppSessionRequest
	redeems []*gatewayv1.RedeemAppCodeRequest
	revokes [][32]byte // RevokeAppSession calls; a hash is revoked once
}

func answer[T any](m *T) (*connect.Response[T], error) {
	if m == nil {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	return connect.NewResponse(m), nil
}

func (f *appsTunnel) CheckAppSession(_ context.Context, r *connect.Request[gatewayv1.CheckAppSessionRequest]) (*connect.Response[gatewayv1.CheckAppSessionResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checks = append(f.checks, r.Msg)
	return answer(f.check)
}

func (f *appsTunnel) RedeemAppCode(_ context.Context, r *connect.Request[gatewayv1.RedeemAppCodeRequest]) (*connect.Response[gatewayv1.RedeemAppCodeResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.redeems = append(f.redeems, r.Msg)
	return answer(f.redeem)
}

func (f *appsTunnel) RevokeAppSession(_ context.Context, r *connect.Request[gatewayv1.RevokeAppSessionRequest]) (*connect.Response[gatewayv1.RevokeAppSessionResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := [32]byte(r.Msg.GetTokenHash())
	revoked := !slices.Contains(f.revokes, h)
	f.revokes = append(f.revokes, h)
	return connect.NewResponse(&gatewayv1.RevokeAppSessionResponse{Revoked: revoked}), nil
}

// isRevoked reports whether the app session of hash was revoked.
func (f *appsTunnel) isRevoked(hash [32]byte) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.revokes, hash)
}

func (f *appsTunnel) GetGatewayTLSCert(context.Context, *connect.Request[gatewayv1.GetGatewayTLSCertRequest]) (*connect.Response[gatewayv1.GetGatewayTLSCertResponse], error) {
	return answer(f.tls)
}

// CheckAppSession sends the token's hash, never the token, and takes the
// answer's user with its agent run only when the run is the user's.
func TestTunnelCheckAppSession(t *testing.T) {
	app, res, team, agent, run := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	f := &appsTunnel{check: &gatewayv1.CheckAppSessionResponse{SessionId: app.String(), ResourceId: res.String(), ExpiresAt: timestamppb.New(exp),
		User: &gatewayv1.AuthenticateUserResponse{UserId: testUserID.String(), Login: "alice", TeamIds: []string{team.String()},
			Country: "NL", MfaAgeSeconds: 42, MfaMethod: "totp"}}}
	c := newAgentTunnel(t, f)
	ip := netip.MustParseAddr("203.0.113.7")
	hash := sha256.Sum256([]byte("app-token-value"))

	s, err := c.CheckAppSession(t.Context(), hash, ip)
	require.NoError(t, err)
	assert.Equal(t, app, s.ID)
	assert.Equal(t, res, s.ResourceID)
	assert.Equal(t, testUserID, s.User.ID)
	assert.Equal(t, []uuid.UUID{team}, s.User.TeamIDs)
	assert.Equal(t, int64(42), s.User.MFAAgeSeconds)
	assert.Nil(t, s.User.Agent)
	f.mu.Lock()
	assert.Equal(t, hash[:], f.checks[0].GetTokenHash())
	assert.Equal(t, "203.0.113.7", f.checks[0].GetClientIp())
	f.mu.Unlock()

	f.check.User.Agent = &gatewayv1.AgentInfo{AgentId: agent.String(), RunId: run.String(), SponsorUserId: testUserID.String()}
	s, err = c.CheckAppSession(t.Context(), hash, ip)
	require.NoError(t, err)
	require.NotNil(t, s.User.Agent)
	assert.Equal(t, run, s.User.Agent.RunID)

	f.check.User.Agent.SponsorUserId = uuid.NewString()
	_, err = c.CheckAppSession(t.Context(), hash, ip)
	require.ErrorIs(t, err, errAppAnswer, "a run of another sponsor")
	f.check.User.Agent = nil
	f.check.ExpiresAt = nil
	_, err = c.CheckAppSession(t.Context(), hash, ip)
	require.ErrorIs(t, err, errAppAnswer, "no expiry")
	f.check = nil
	_, err = c.CheckAppSession(t.Context(), hash, ip)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

// RedeemAppCode sends the code with its state; an access token goes alone
// and is its own token.
func TestTunnelRedeemAppCodeCall(t *testing.T) {
	app, res := uuid.New(), uuid.New()
	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	f := &appsTunnel{redeem: &gatewayv1.RedeemAppCodeResponse{SessionId: app.String(), Token: "new-token", ExpiresAt: timestamppb.New(exp)}}
	c := newAgentTunnel(t, f)
	ip := netip.MustParseAddr("203.0.113.7")

	id, token, got, err := c.RedeemAppCode(t.Context(), res, "the-code", "the-state", ip)
	require.NoError(t, err)
	assert.Equal(t, app, id)
	assert.Equal(t, "new-token", token)
	assert.True(t, got.Equal(exp))
	id, got, err = c.RedeemAccessToken(t.Context(), res, "access-token", ip)
	require.NoError(t, err)
	assert.Equal(t, app, id)
	assert.True(t, got.Equal(exp))
	f.mu.Lock()
	assert.Equal(t, "the-code", f.redeems[0].GetCode())
	assert.Equal(t, "the-state", f.redeems[0].GetState())
	assert.Equal(t, res.String(), f.redeems[0].GetResourceId())
	assert.Equal(t, "access-token", f.redeems[1].GetAccessToken())
	assert.Empty(t, f.redeems[1].GetState())
	f.mu.Unlock()

	f.redeem.SessionId = "not-a-uuid"
	_, _, _, err = c.RedeemAppCode(t.Context(), res, "the-code", "the-state", ip)
	require.ErrorIs(t, err, errAppAnswer)
}

// testAppsPair is a self-signed certificate for *.apps.example.test and its key.
func testAppsPair(t *testing.T) (certPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "apps.example.test"},
		DNSNames: []string{"*.apps.example.test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	require.NoError(t, err)
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder}))
}

// GetGatewayTLSCert returns the pool's certificate with its key, the domain
// and the web URL; a key that does not match is an error that never shows it.
func TestTunnelGetGatewayTLSCertCall(t *testing.T) {
	certPEM, keyPEM := testAppsPair(t)
	f := &appsTunnel{tls: &gatewayv1.GetGatewayTLSCertResponse{CertPem: certPEM, KeyPem: keyPEM, Domain: "apps.example.test",
		WebUrl: "https://werbot.example.test"}}
	c := newAgentTunnel(t, f)
	cert, domain, web, err := c.GetGatewayTLSCert(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "apps.example.test", domain)
	assert.Equal(t, "https://werbot.example.test", web)
	require.NotNil(t, cert.Leaf)
	assert.Equal(t, []string{"*.apps.example.test"}, cert.Leaf.DNSNames)

	_, otherKey := testAppsPair(t)
	f.tls.KeyPem = otherKey
	var logs bytes.Buffer
	_, _, _, err = c.GetGatewayTLSCert(t.Context())
	require.Error(t, err)
	slog.New(slog.NewTextHandler(&logs, nil)).Error("apps", "error", err)
	assert.NotContains(t, logs.String(), "PRIVATE KEY")
	assert.NotContains(t, err.Error(), otherKey[40:80])
}

// RevokeAppSession sends the token's hash, never the token, and answers
// whether an app session was live.
func TestTunnelRevokeAppSession(t *testing.T) {
	f := &appsTunnel{}
	c := newAgentTunnel(t, f)
	hash := sha256.Sum256([]byte("app-token-value"))
	revoked, err := c.RevokeAppSession(t.Context(), hash)
	require.NoError(t, err)
	assert.True(t, revoked)
	revoked, err = c.RevokeAppSession(t.Context(), hash)
	require.NoError(t, err)
	assert.False(t, revoked, "already revoked")
	assert.Equal(t, [][32]byte{hash, hash}, f.revokes)
}

// StartSession sends the app session of an http session; none for others.
func TestTunnelStartSessionAppSessionID(t *testing.T) {
	f := &agentTunnel{}
	c := newAgentTunnel(t, f)
	ip := netip.MustParseAddr("203.0.113.7")
	app := uuid.New()
	_, err := c.StartSession(t.Context(), testUserID, uuid.New(), ip, KindHTTP, "grafana", "", nil, nil,
		startArgs{Front: "https", Transport: "internal", AppSessionID: app})
	require.NoError(t, err)
	_, err = c.StartSession(t.Context(), testUserID, uuid.New(), ip, KindStream, "db:5432", "", nil, nil, startArgs{})
	require.NoError(t, err)
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Equal(t, app.String(), f.starts[0].GetAppSessionId())
	assert.Equal(t, "https", f.starts[0].GetFront())
	assert.Empty(t, f.starts[1].GetAppSessionId())
}
