package app

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/hostagent"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// newServices registers host_cert.expiry on the River client.
func TestServicesRegisterHostCertExpiry(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	assert.True(t, s.d.Jobs.PeriodicJobs().RemoveByID("host_cert.expiry"))
}

// TestSSHCAServicesAgentTokens: served, CAService and HostService answer the
// owner; a run token is refused on every admin method (preflight §7 #56).
func TestSSHCAServicesAgentTokens(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	cas := werbotv1connect.NewCAServiceClient(http.DefaultClient, r.base)
	hosts := werbotv1connect.NewHostServiceClient(http.DefaultClient, r.base)
	id := uuid.NewString()
	admin := map[string]func(token string) error{
		"ListCAs": func(tok string) error {
			_, err := cas.ListCAs(ctx, withBearer(&werbotv1.ListCAsRequest{}, tok))
			return err
		},
		"StartRotation": func(tok string) error {
			_, err := cas.StartRotation(ctx, withBearer(&werbotv1.StartRotationRequest{Purpose: "host"}, tok))
			return err
		},
		"FinishRotation": func(tok string) error {
			_, err := cas.FinishRotation(ctx, withBearer(&werbotv1.FinishRotationRequest{Purpose: "host"}, tok))
			return err
		},
		"ListHosts": func(tok string) error {
			_, err := hosts.ListHosts(ctx, withBearer(&werbotv1.HostServiceListHostsRequest{}, tok))
			return err
		},
		"RevokeHost": func(tok string) error {
			_, err := hosts.RevokeHost(ctx, withBearer(&werbotv1.HostServiceRevokeHostRequest{Id: id}, tok))
			return err
		},
		"CreateJoinToken": func(tok string) error {
			_, err := hosts.CreateJoinToken(ctx, withBearer(&werbotv1.HostServiceCreateJoinTokenRequest{Name: "web"}, tok))
			return err
		},
		"ListJoinTokens": func(tok string) error {
			_, err := hosts.ListJoinTokens(ctx, withBearer(&werbotv1.HostServiceListJoinTokensRequest{}, tok))
			return err
		},
		"RevokeJoinToken": func(tok string) error {
			_, err := hosts.RevokeJoinToken(ctx, withBearer(&werbotv1.HostServiceRevokeJoinTokenRequest{Id: id}, tok))
			return err
		},
	}
	run := r.runToken(t, "claude")
	for name, call := range admin {
		assertDenied(t, call(run), "not allowed for agent tokens", name)
	}

	list, err := cas.ListCAs(ctx, withBearer(&werbotv1.ListCAsRequest{}, r.token))
	require.NoError(t, err, "the owner's CLI token")
	var purposes []string
	for _, ca := range list.Msg.GetCas() {
		purposes = append(purposes, ca.GetPurpose())
	}
	assert.Equal(t, []string{"user", "target", "host", "oauth"}, purposes, "the owner of the first organization sees the AS key too")
	_, err = hosts.ListHosts(ctx, connect.NewRequest(&werbotv1.HostServiceListHostsRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "admin methods need a principal")
	_, err = hosts.BeginRenew(ctx, connect.NewRequest(&werbotv1.HostServiceBeginRenewRequest{HostId: "x"}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "the validate interceptor runs on the public methods")
	_, err = hosts.BeginRenew(ctx, connect.NewRequest(&werbotv1.HostServiceBeginRenewRequest{HostId: id}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "BeginRenew is public: no principal, the handler answers")
}

// TestSetCredentialSSHCAAPI: through the interceptors, the handler and the
// real credential service, ssh_ca stores no value and refuses one, and the
// other kinds still refuse an empty value (Ruling G1).
func TestSetCredentialSSHCAAPI(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	gw, err := werbotv1connect.NewGatewayServiceClient(r.web, r.base).CreateGateway(ctx,
		connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "gw"}))
	require.NoError(t, err)
	res := werbotv1connect.NewResourceServiceClient(r.web, r.base)
	created, err := res.CreateResource(ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{Name: "web", Type: "ssh",
		GatewayId: gw.Msg.GetGateway().GetId(), Config: sshConfig(t)}))
	require.NoError(t, err)
	set := func(kind string, value []byte) error {
		_, err := res.SetCredential(ctx, connect.NewRequest(&werbotv1.SetCredentialRequest{
			ResourceId: created.Msg.GetResource().GetId(), Kind: kind, Value: value}))
		return err
	}

	require.NoError(t, set("ssh_ca", nil))
	err = set("ssh_ca", []byte("x"))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.ErrorContains(t, err, "ssh_ca takes no value")
	err = set("password", nil)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.ErrorContains(t, err, "credential value is empty")
}

// TestHostAPILogsNoSecrets: enroll, renew and refused calls of the public
// HostService leave no join token, renewal nonce or signature in the
// server log, the answers or the audit data (preflight §7 #58).
func TestHostAPILogsNoSecrets(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	logs := &syncBuffer{}
	cfg := config.Config{HTTPAddr: freeAddr(t), Env: "development"}
	startServe(t, cfg, pool, nil, nil, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	base, ctx := "http://"+cfg.HTTPAddr, context.Background()
	web, _ := jarClient(t, http.DefaultTransport)
	_, err := werbotv1connect.NewAuthServiceClient(web, base).Setup(ctx, connect.NewRequest(ownerSetup))
	require.NoError(t, err)
	tok, err := werbotv1connect.NewHostServiceClient(web, base).CreateJoinToken(ctx,
		connect.NewRequest(&werbotv1.HostServiceCreateJoinTokenRequest{Name: "web"}))
	require.NoError(t, err)
	token := tok.Msg.GetToken()

	env, key := newHostEnv(t)
	enroll := func(tok string) error {
		return hostagent.Enroll(ctx, env, hostagent.EnrollOptions{Server: base, Token: strings.NewReader(tok), Principals: []string{"web-1"}})
	}
	bad := token[:len(token)-1] + "A"
	if strings.HasSuffix(token, "A") {
		bad = token[:len(token)-1] + "B"
	}
	refusal := enroll(bad)
	require.ErrorContains(t, refusal, "invalid join token")
	require.NoError(t, enroll(token))
	require.NoError(t, hostagent.Renew(ctx, env))
	var st hostagent.State
	require.NoError(t, json.Unmarshal(readHostFile(t, env, "host.json"), &st))
	hosts := werbotv1connect.NewHostServiceClient(http.DefaultClient, base)
	begin, err := hosts.BeginRenew(ctx, connect.NewRequest(&werbotv1.HostServiceBeginRenewRequest{HostId: st.HostID}))
	require.NoError(t, err)
	nonce := begin.Msg.GetNonce()
	sig, err := newSigner(t).Sign(rand.Reader, nonce) // another key's signature: refused
	require.NoError(t, err)
	_, err = hosts.Renew(ctx, connect.NewRequest(&werbotv1.HostServiceRenewRequest{HostId: st.HostID, Nonce: nonce,
		Signature: gossh.Marshal(sig), HostKey: authorized(key.PublicKey())}))
	require.ErrorContains(t, err, "invalid renewal")

	var audit string
	require.NoError(t, sys.QueryRow(ctx, "SELECT coalesce(string_agg(data::text, ' '), '') FROM audit_event").Scan(&audit))
	out := logs.String() + env.Out.(*syncBuffer).String() + audit + refusal.Error() + err.Error()
	for name, secret := range map[string]string{"join token": token, "refused token": bad, "nonce": base64.StdEncoding.EncodeToString(nonce),
		"nonce (hex)": hex.EncodeToString(nonce), "signature": base64.StdEncoding.EncodeToString(sig.Blob)} {
		if strings.Contains(out, secret) {
			t.Fatal("a secret leaked: " + name)
		}
	}
	assert.Contains(t, logs.String(), "server started", "the scan read the server log")
}
