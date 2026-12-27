package tunnel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// fakeApps answers the app calls with ref, token and err and records them.
type fakeApps struct {
	mu      sync.Mutex
	ref     AppRef
	token   string
	revoked bool // the answer of Revoke
	err     error
	calls   []appCall
}

// appCall is one call: the caller and what it named.
type appCall struct {
	op                  string
	g                   Gateway
	resource            uuid.UUID
	code, state, access string
	hash                [32]byte
}

func (a *fakeApps) record(c appCall) (AppRef, error) {
	c.g.CertSerial = "" // the certificate's, not what the pool is
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, c)
	return a.ref, a.err
}

func (a *fakeApps) RedeemCode(_ context.Context, g Gateway, resourceID uuid.UUID, code, state string) (AppRef, string, error) {
	ref, err := a.record(appCall{op: "code", g: g, resource: resourceID, code: code, state: state})
	return ref, a.token, err
}

func (a *fakeApps) RedeemToken(_ context.Context, g Gateway, resourceID uuid.UUID, raw string) (AppRef, error) {
	return a.record(appCall{op: "token", g: g, resource: resourceID, access: raw})
}

func (a *fakeApps) Check(_ context.Context, g Gateway, hash [32]byte) (AppRef, error) {
	return a.record(appCall{op: "check", g: g, hash: hash})
}

func (a *fakeApps) Revoke(_ context.Context, g Gateway, hash [32]byte) (bool, error) {
	_, err := a.record(appCall{op: "revoke", g: g, hash: hash})
	return a.revoked, err
}

func (a *fakeApps) TLS(_ context.Context, g Gateway) ([]byte, []byte, string, error) {
	_, err := a.record(appCall{op: "tls", g: g})
	return []byte("CERT"), []byte("KEY"), "apps.example.test", err
}

func (a *fakeApps) last() appCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls[len(a.calls)-1]
}

// appBench is a bench whose handler serves apps from fa, with MFA ages and
// its log in logs.
func appBench(t *testing.T, fa *fakeApps, logs *bytes.Buffer) (*gw, *fakeMFA) {
	t.Helper()
	mfa := newFakeMFA()
	b := newBenchTLS(t, nil, nil, func(d *Deps) {
		d.Apps, d.WebURL, d.MFA = fa, "https://werbot.example.test", mfa
		d.Logger = slog.New(slog.NewTextHandler(logs, nil))
	})
	return b.instance(t, b.org, uuid.New()), mfa
}

const (
	appCode  = "code-of-the-login-0123456789"
	appState = "c3RhdGUtb2YtdGhlLWJyb3dzZXItMDEyMzQ1Njc4OWE"
	appToken = "token-of-the-app-session-0123456789"
)

// A code is redeemed for the caller's pool with its state; the answer is the
// app session and its new token. An access token is redeemed as it is and
// gets no token back. A domain refusal is PermissionDenied, a failure, which a
// gateway must not take for one, Unavailable; neither the code, the state nor a
// token reaches the log.
func TestRedeemAppCodeRPC(t *testing.T) {
	var logs bytes.Buffer
	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	fa := &fakeApps{ref: AppRef{ID: uuid.New(), ExpiresAt: exp}, token: appToken}
	g, _ := appBench(t, fa, &logs)
	res := uuid.New()

	out, err := g.client.RedeemAppCode(ctx, connect.NewRequest(&gatewayv1.RedeemAppCodeRequest{
		By: &gatewayv1.RedeemAppCodeRequest_Code{Code: appCode}, State: appState, ResourceId: res.String(), ClientIp: "203.0.113.7"}))
	require.NoError(t, err)
	assert.Equal(t, fa.ref.ID.String(), out.Msg.GetSessionId())
	assert.Equal(t, appToken, out.Msg.GetToken())
	assert.True(t, out.Msg.GetExpiresAt().AsTime().Equal(exp))
	assert.Equal(t, appCall{op: "code", g: g.Gateway, resource: res, code: appCode, state: appState}, fa.last())

	out, err = g.client.RedeemAppCode(ctx, connect.NewRequest(&gatewayv1.RedeemAppCodeRequest{
		By: &gatewayv1.RedeemAppCodeRequest_AccessToken{AccessToken: "access-token-value"}, ResourceId: res.String(), ClientIp: "203.0.113.7"}))
	require.NoError(t, err)
	assert.Empty(t, out.Msg.GetToken(), "an access token is its own token")
	assert.Equal(t, appCall{op: "token", g: g.Gateway, resource: res, access: "access-token-value"}, fa.last())

	for _, cause := range []error{apperr.ErrPermissionDenied, apperr.ErrNotFound, apperr.ErrUnauthenticated} {
		fa.err = cause
		_, err = g.client.RedeemAppCode(ctx, connect.NewRequest(&gatewayv1.RedeemAppCodeRequest{
			By: &gatewayv1.RedeemAppCodeRequest_Code{Code: appCode}, State: appState, ResourceId: res.String(), ClientIp: "203.0.113.7"}))
		wantCode(t, err, connect.CodePermissionDenied, "app login refused")
	}
	fa.err = errors.New("database down")
	_, err = g.client.RedeemAppCode(ctx, connect.NewRequest(&gatewayv1.RedeemAppCodeRequest{
		By: &gatewayv1.RedeemAppCodeRequest_AccessToken{AccessToken: "access-token-value"}, ResourceId: res.String(), ClientIp: "203.0.113.7"}))
	wantCode(t, err, connect.CodeUnavailable, "authentication unavailable")
	assert.Contains(t, logs.String(), "database down", "a failure is logged")
	for _, secret := range []string{appCode, appState, appToken, "access-token-value"} {
		assert.NotContains(t, logs.String(), secret)
		assert.NotContains(t, err.Error(), secret)
	}
}

// CheckAppSession answers the app session of a token hash in the caller's
// pool with its user as AuthenticateUser does: login, teams, the country of
// the client, the agent run and the MFA age of the session's binding; an
// agent gets no MFA age. Anything else is NotFound.
func TestCheckAppSessionRPC(t *testing.T) {
	var logs bytes.Buffer
	team := uuid.New()
	user := User{ID: uuid.New(), Login: "alice", TeamIDs: []uuid.UUID{team}}
	us := uuid.New()
	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	fa := &fakeApps{ref: AppRef{ID: uuid.New(), ResourceID: uuid.New(), User: user, Binding: "web:" + us.String(), ExpiresAt: exp}}
	g, mfa := appBench(t, fa, &logs)
	mfa.age, mfa.method = 42, "totp"
	hash := sha256.Sum256([]byte(appToken))

	out, err := g.client.CheckAppSession(ctx, connect.NewRequest(&gatewayv1.CheckAppSessionRequest{TokenHash: hash[:], ClientIp: "203.0.113.7"}))
	require.NoError(t, err)
	m := out.Msg
	assert.Equal(t, fa.ref.ID.String(), m.GetSessionId())
	assert.Equal(t, fa.ref.ResourceID.String(), m.GetResourceId())
	assert.True(t, m.GetExpiresAt().AsTime().Equal(exp))
	u := m.GetUser()
	assert.Equal(t, user.ID.String(), u.GetUserId())
	assert.Equal(t, "alice", u.GetLogin())
	assert.Equal(t, []string{team.String()}, u.GetTeamIds())
	assert.Equal(t, "NL", u.GetCountry())
	assert.Equal(t, int64(42), u.GetMfaAgeSeconds())
	assert.Equal(t, "totp", u.GetMfaMethod())
	assert.NotNil(t, u.GetAuthenticatedAt())
	assert.Nil(t, u.GetAgent())
	assert.Equal(t, appCall{op: "check", g: g.Gateway, hash: hash}, fa.last())
	mfa.mu.Lock()
	assert.Equal(t, []string{"web:" + us.String()}, mfa.ages)
	mfa.mu.Unlock()

	run := uuid.New()
	fa.ref.User.Agent = &AgentRef{AgentID: uuid.New(), RunID: run}
	fa.ref.Binding = "cli:" + uuid.NewString()
	out, err = g.client.CheckAppSession(ctx, connect.NewRequest(&gatewayv1.CheckAppSessionRequest{TokenHash: hash[:], ClientIp: "203.0.113.7"}))
	require.NoError(t, err)
	assert.Equal(t, run.String(), out.Msg.GetUser().GetAgent().GetRunId())
	assert.Equal(t, user.ID.String(), out.Msg.GetUser().GetAgent().GetSponsorUserId())
	assert.Equal(t, int64(NoMFA), out.Msg.GetUser().GetMfaAgeSeconds(), "an agent has no second factor")

	for _, cause := range []error{apperr.ErrNotFound, apperr.ErrPermissionDenied} {
		fa.err = cause
		_, err = g.client.CheckAppSession(ctx, connect.NewRequest(&gatewayv1.CheckAppSessionRequest{TokenHash: hash[:], ClientIp: "203.0.113.7"}))
		wantCode(t, err, connect.CodeNotFound, "app session not found")
	}
	for cause, code := range map[error]connect.Code{ // no answer about the session, so no refusal: the gateway keeps it
		errors.New("database down"): connect.CodeUnavailable,
		context.Canceled:            connect.CodeCanceled,
		context.DeadlineExceeded:    connect.CodeUnavailable,
	} {
		fa.err = cause
		_, err = g.client.CheckAppSession(ctx, connect.NewRequest(&gatewayv1.CheckAppSessionRequest{TokenHash: hash[:], ClientIp: "203.0.113.7"}))
		wantCode(t, err, code, "")
	}
	_, err = g.client.CheckAppSession(ctx, connect.NewRequest(&gatewayv1.CheckAppSessionRequest{TokenHash: hash[:5], ClientIp: "203.0.113.7"}))
	wantCode(t, err, connect.CodeInvalidArgument, "")
}

// The pool's certificate, key and domain go only to the caller, with the
// web URL; a pool without one is FailedPrecondition. The key is never logged.
func TestGetGatewayTLSCertRPC(t *testing.T) {
	var logs bytes.Buffer
	fa := &fakeApps{}
	g, _ := appBench(t, fa, &logs)
	out, err := g.client.GetGatewayTLSCert(ctx, connect.NewRequest(&gatewayv1.GetGatewayTLSCertRequest{}))
	require.NoError(t, err)
	assert.Equal(t, "CERT", out.Msg.GetCertPem())
	assert.Equal(t, "KEY", out.Msg.GetKeyPem())
	assert.Equal(t, "apps.example.test", out.Msg.GetDomain())
	assert.Equal(t, "https://werbot.example.test", out.Msg.GetWebUrl())
	assert.Equal(t, appCall{op: "tls", g: g.Gateway}, fa.last())

	fa.err = apperr.ErrFailedPrecondition
	_, err = g.client.GetGatewayTLSCert(ctx, connect.NewRequest(&gatewayv1.GetGatewayTLSCertRequest{}))
	wantCode(t, err, connect.CodeFailedPrecondition, "")
	assert.NotContains(t, logs.String(), "KEY")
}

// Without Apps the app calls are unimplemented.
func TestAppsUnimplemented(t *testing.T) {
	b := newBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	_, err := g.client.GetGatewayTLSCert(ctx, connect.NewRequest(&gatewayv1.GetGatewayTLSCertRequest{}))
	wantCode(t, err, connect.CodeUnimplemented, "")
	hash := sha256.Sum256([]byte(appToken))
	_, err = g.client.CheckAppSession(ctx, connect.NewRequest(&gatewayv1.CheckAppSessionRequest{TokenHash: hash[:], ClientIp: "203.0.113.7"}))
	wantCode(t, err, connect.CodeUnimplemented, "")
	_, err = g.client.RedeemAppCode(ctx, connect.NewRequest(&gatewayv1.RedeemAppCodeRequest{
		By: &gatewayv1.RedeemAppCodeRequest_Code{Code: appCode}, State: appState, ResourceId: uuid.NewString(), ClientIp: "203.0.113.7"}))
	wantCode(t, err, connect.CodeUnimplemented, "")
	_, err = g.client.RevokeAppSession(ctx, connect.NewRequest(&gatewayv1.RevokeAppSessionRequest{TokenHash: hash[:]}))
	wantCode(t, err, connect.CodeUnimplemented, "")
}
