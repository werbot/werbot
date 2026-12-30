package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/tunnel"
)

const sidMarker = "sid-marker"

// storeOf creates store name of the fixture organization offered to pools:
// approle with the secret sidMarker, or jwt with audience aud.
func (s mcpStage) storeOf(t *testing.T, name, method string, pools ...uuid.UUID) uuid.UUID {
	t.Helper()
	in := credential.SecretStoreInput{Name: name, Address: "https://vault.example", AuthMethod: method, PoolIDs: pools,
		KVMounts: map[string]int{"secret": 2, "old": 1}}
	switch method {
	case "approle":
		in.AuthSecret, in.AuthConfig = sidMarker, map[string]string{"role_id": "r1"}
	case "jwt":
		in.AuthConfig = map[string]string{"role": "werbot", "audience": "openbao"}
	}
	st, err := s.stage4.d.Credential.CreateSecretStore(context.Background(), s.f.Principal(s.f.OwnerID), in)
	require.NoError(t, err)
	return st.ID
}

// gwOf is the fixture instance of pool, or of pool in org.
func gwOf(org, pool, instance uuid.UUID) tunnel.Gateway {
	return tunnel.Gateway{ID: pool, InstanceID: instance, OrgID: org}
}

// A pool's snapshot holds only the stores offered to it, with the resources
// of the pool referring to each, and never login material; equal data gives
// equal bytes.
func TestSnapshotSecretStoresOnlyOwnPool(t *testing.T) {
	s := newMCPStage(t)
	ctx := context.Background()
	main := s.storeOf(t, "main", "approle", s.f.GatewayID)
	s.storeOf(t, "other", "jwt", s.f.OtherGatewayID)
	dbtest.SecretStore(t, s.pool, dbtest.Org(t, s.pool), "foreign", s.f.GatewayID)
	require.NoError(t, s.stage4.d.Credential.SetRef(ctx, s.f.OrgID, s.f.ResourceID, credential.SlotPrimary,
		connector.CredentialPassword, "vault://main/secret/app/db#password"))

	snap, err := buildSnapshot(ctx, s.d.Snapshots, s.f.OrgID, s.f.GatewayID)
	require.NoError(t, err)
	want := []*gatewayv1.SecretStore{{Id: main.String(), Name: "main", Kind: "vault", Address: "https://vault.example",
		KvMounts: map[string]int32{"secret": 2, "old": 1}, AuthMethod: "approle", AuthConfig: map[string]string{"role_id": "r1"},
		ResourceIds: []string{s.f.ResourceID.String()}}}
	assert.True(t, proto.Equal(&gatewayv1.Snapshot{SecretStores: want}, &gatewayv1.Snapshot{SecretStores: snap.GetSecretStores()}),
		"secret stores %v", snap.GetSecretStores())
	js, err := protojson.Marshal(snap)
	require.NoError(t, err)
	if strings.Contains(string(js), sidMarker) || strings.Contains(string(js), "auth_secret") || strings.Contains(string(js), "authSecret") {
		t.Fatal("snapshot carries login material")
	}
	again, err := buildSnapshot(ctx, s.d.Snapshots, s.f.OrgID, s.f.GatewayID)
	require.NoError(t, err)
	assert.Equal(t, marshalSnapshot(t, snap), marshalSnapshot(t, again))

	other, err := buildSnapshot(ctx, s.d.Snapshots, s.f.OrgID, s.f.OtherGatewayID)
	require.NoError(t, err)
	require.Len(t, other.GetSecretStores(), 1)
	assert.Equal(t, "other", other.GetSecretStores()[0].GetName())
	base, err := s.d.Snapshots.Org(ctx, s.f.OrgID)
	require.NoError(t, err)
	assert.Empty(t, base.GetSecretStores(), "stores are a pool part")
}

// The tunnel credentials carry a reference as kind and ref without a value.
func TestRevealCredentialRef(t *testing.T) {
	s := newMCPStage(t)
	ctx := context.Background()
	s.storeOf(t, "main", "approle", s.f.GatewayID)
	require.NoError(t, s.stage4.d.Credential.SetRef(ctx, s.f.OrgID, s.f.ResourceID, credential.SlotPrimary,
		connector.CredentialPassword, "vault://main/secret/app/db#password"))
	sec, err := s.d.Credentials.Reveal(ctx, tunnel.SessionStart{OrgID: s.f.OrgID, ResourceID: s.f.ResourceID}, "ssh")
	require.NoError(t, err)
	assert.Equal(t, tunnel.Secret{Kind: "password", Ref: "vault://main/secret/app/db#password"}, sec)
}

// AuthSecret opens the secret of an approle store of the caller's pool;
// a jwt store has none.
func TestGetSecretStoreAuth(t *testing.T) {
	s := newMCPStage(t)
	ctx := context.Background()
	g := gwOf(s.f.OrgID, s.f.GatewayID, s.f.InstanceID)
	got, err := s.d.SecretStores.AuthSecret(ctx, g, s.storeOf(t, "main", "approle", s.f.GatewayID))
	require.NoError(t, err)
	if got != sidMarker {
		t.Fatal("auth secret not returned")
	}
	_, err = s.d.SecretStores.AuthSecret(ctx, g, s.storeOf(t, "jwt", "jwt", s.f.GatewayID))
	assert.ErrorIs(t, err, apperr.ErrFailedPrecondition)
}

// An instance of a pool outside pool_ids, another organization's store and
// an unknown store are the same NotFound, for both kinds of login material.
func TestGetSecretStoreAuthForeignPoolDenied(t *testing.T) {
	s := newMCPStage(t)
	ctx := context.Background()
	approle := s.storeOf(t, "main", "approle", s.f.GatewayID)
	jwt := s.storeOf(t, "jwt", "jwt", s.f.GatewayID)
	other := gwOf(s.f.OrgID, s.f.OtherGatewayID, s.f.OtherInstanceID)
	foreignOrg := dbtest.Org(t, s.pool)
	foreign := gwOf(foreignOrg, dbtest.Gateway(t, s.pool, foreignOrg, "edge"), uuid.New())
	for _, g := range []tunnel.Gateway{other, foreign} {
		for _, id := range []uuid.UUID{approle, jwt, uuid.New()} {
			_, err := s.d.SecretStores.AuthSecret(ctx, g, id)
			assert.ErrorIs(t, err, apperr.ErrNotFound)
			assert.Equal(t, "secret store not found: not found", err.Error())
		}
	}
}

// The workload JWT verifies with the /oauth/keys key and names the pool,
// the instance and the organization for the store's audience for 300 s; an
// approle store gets none.
func TestIssueWorkloadJWTClaims(t *testing.T) {
	s := newMCPStage(t)
	ctx := context.Background()
	g := gwOf(s.f.OrgID, s.f.GatewayID, s.f.InstanceID)
	jwt, exp, err := s.d.SecretStores.WorkloadJWT(ctx, g, s.storeOf(t, "main", "jwt", s.f.GatewayID))
	require.NoError(t, err)
	c, err := (&assertionCheck{keys: s.keys, issuer: testIssuer, audience: "openbao"}).verify(jwt)
	require.NoError(t, err)
	assert.Equal(t, "gateway:"+s.f.GatewayID.String()+"/"+s.f.InstanceID.String(), c["sub"])
	assert.Equal(t, s.f.GatewayID.String(), c["werbot_pool"])
	assert.Equal(t, s.f.OrgID.String(), c["werbot_org"])
	assert.InDelta(t, 300, c["exp"].(float64)-c["iat"].(float64), 0)
	assert.Equal(t, int64(c["exp"].(float64)), exp.Unix())
	jti, err := uuid.Parse(c["jti"].(string))
	require.NoError(t, err)
	assert.Equal(t, uuid.Version(7), jti.Version())

	_, _, err = s.d.SecretStores.WorkloadJWT(ctx, g, s.storeOf(t, "role", "approle", s.f.GatewayID))
	assert.ErrorIs(t, err, apperr.ErrFailedPrecondition)
}

// Without the AS signing key no workload JWT is served: Unavailable, never a panic.
func TestIssueWorkloadJWTWithoutKey(t *testing.T) {
	s := newMCPStage(t)
	store := s.storeOf(t, "main", "jwt", s.f.GatewayID)
	jwt, _, err := tunnelSecretStores{c: s.stage4.d.Credential}.WorkloadJWT(context.Background(),
		gwOf(s.f.OrgID, s.f.GatewayID, s.f.InstanceID), store)
	assert.ErrorIs(t, err, apperr.ErrUnavailable)
	assert.Empty(t, jwt)
}

// Another organization's instance and a pool outside pool_ids get NotFound.
func TestIssueWorkloadJWTForeignOrgDenied(t *testing.T) {
	s := newMCPStage(t)
	ctx := context.Background()
	store := s.storeOf(t, "main", "jwt", s.f.GatewayID)
	foreignOrg := dbtest.Org(t, s.pool)
	for _, g := range []tunnel.Gateway{gwOf(s.f.OrgID, s.f.OtherGatewayID, s.f.OtherInstanceID),
		gwOf(foreignOrg, dbtest.Gateway(t, s.pool, foreignOrg, "edge"), uuid.New())} {
		jwt, _, err := s.d.SecretStores.WorkloadJWT(ctx, g, store)
		assert.ErrorIs(t, err, apperr.ErrNotFound)
		assert.Empty(t, jwt)
	}
}

// Sessions.End passes the fetches of the result: the server audits them.
func TestSecretFetchThroughTunnelSessions(t *testing.T) {
	s := newMCPStage(t)
	ctx := context.Background()
	id, err := s.d.Sessions.Start(ctx, tunnel.SessionStart{OrgID: s.f.OrgID, GatewayID: s.f.GatewayID, InstanceID: s.f.InstanceID,
		UserID: s.f.MemberID, ResourceID: s.f.ResourceID, ClientIP: netip.MustParseAddr("10.0.0.1"), Kind: "stream"})
	require.NoError(t, err)
	require.NoError(t, s.d.Sessions.End(ctx, s.f.OrgID, s.f.InstanceID, id, "closed", nil,
		&tunnel.SessionResult{SecretFetches: []tunnel.SecretFetch{{Store: "main", Mount: "secret", Path: "app/db", Version: 2}}}))
	var n int
	require.NoError(t, s.sys.QueryRow(ctx, `SELECT count(*) FROM audit_event WHERE action = 'secret.fetch'
		AND data = jsonb_build_object('store', 'main', 'mount', 'secret', 'path', 'app/db', 'version', 2, 'session_id', $1::text)`,
		id.String()).Scan(&n))
	assert.Equal(t, 1, n)
}

// A new or changed store of the pool reaches its open stream within 2 s.
func TestSnapshotSecretStoresPushed(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	httpAddr := freeAddr(t)
	cfg := config.Config{HTTPAddr: httpAddr, MetricsAddr: freeAddr(t), GatewayAddr: freeAddr(t), Env: "development",
		PublicURL: "http://" + httpAddr, WebEmbedded: true}
	startServe(t, cfg, pool, nil, fstest.MapFS{}, slog.New(slog.DiscardHandler))
	ctx, api := context.Background(), "http://"+httpAddr
	hc, _ := jarClient(t, http.DefaultTransport)
	_, err := werbotv1connect.NewAuthServiceClient(hc, api).Setup(ctx, connect.NewRequest(ownerSetup))
	require.NoError(t, err)
	gws := werbotv1connect.NewGatewayServiceClient(hc, api)
	created, err := gws.CreateGateway(ctx, connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "edge"}))
	require.NoError(t, err)
	tok, err := gws.CreateJoinToken(ctx, connect.NewRequest(&werbotv1.CreateJoinTokenRequest{GatewayId: created.Msg.GetGateway().GetId()}))
	require.NoError(t, err)
	gw := enroll(t, werbotv1connect.NewGatewayEnrollServiceClient(http.DefaultClient, api), tok.Msg.GetToken())
	poolID := uuid.MustParse(created.Msg.GetGateway().GetId())
	var org uuid.UUID
	require.NoError(t, sys.QueryRow(ctx, "SELECT org_id FROM gateway WHERE id = $1", poolID).Scan(&org))

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st := gw.client.Connect(sctx)
	require.NoError(t, st.Send(&gatewayv1.ConnectRequest{Msg: &gatewayv1.ConnectRequest_Heartbeat{Heartbeat: &gatewayv1.Heartbeat{Version: "test"}}}))
	snaps := make(chan *gatewayv1.Snapshot, 16)
	go func() {
		for {
			m, err := st.Receive()
			if err != nil {
				close(snaps)
				return
			}
			if m.GetSnapshot() != nil {
				snaps <- m.GetSnapshot()
			}
		}
	}()
	waitStore := func(address string) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			select {
			case snap, ok := <-snaps:
				require.True(t, ok, "stream closed")
				if ss := snap.GetSecretStores(); len(ss) == 1 && ss[0].GetAddress() == address {
					return
				}
			case <-deadline:
				t.Fatalf("no snapshot with store address %s within 2s", address)
			}
		}
	}
	<-snaps // the first snapshot, before the store exists
	id := dbtest.SecretStore(t, pool, org, "main", poolID)
	waitStore("https://vault.example")
	_, err = sys.Exec(ctx, "UPDATE secret_store SET address = 'https://vault2.example' WHERE id = $1", id)
	require.NoError(t, err)
	waitStore("https://vault2.example")
}
