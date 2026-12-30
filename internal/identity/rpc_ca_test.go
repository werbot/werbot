package identity

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/principal"
)

// caRig serves AuthService and CAService behind Middleware with the
// validation interceptor, as serve does; in org, alice is an owner, bob a
// member and carol an admin.
type caRig struct {
	client            werbotv1connect.CAServiceClient
	alice, bob, carol *http.Cookie
	svc               *Service
	pool              *pgxpool.Pool
	org               uuid.UUID
}

func newCARig(t *testing.T) caRig {
	t.Helper()
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	setInstanceAdmin(t, pool, seedUser(t, pool, org, "alice", principal.RoleOwner), true)
	seedUser(t, pool, org, "bob", principal.RoleMember)
	seedUser(t, pool, org, "carol", principal.RoleAdmin)
	opts := connect.WithInterceptors(validate.NewInterceptor())
	mux := http.NewServeMux()
	mux.Handle(werbotv1connect.NewAuthServiceHandler(NewHandler(svc), opts))
	mux.Handle(werbotv1connect.NewCAServiceHandler(NewCAHandler(svc), opts))
	require.NoError(t, oauth.EnsureSigningKey(context.Background(), svc.pool, svc.cfg.Box)) // made at bootstrap; owners list it
	srv := httptest.NewServer(Middleware(svc, nil)(mux))
	t.Cleanup(srv.Close)
	auth := werbotv1connect.NewAuthServiceClient(srv.Client(), srv.URL)
	cookie := func(login string) *http.Cookie {
		res, err := auth.Login(context.Background(), connect.NewRequest(&werbotv1.LoginRequest{Email: login + "@example.com", Password: testPassword}))
		require.NoError(t, err)
		c, err := http.ParseSetCookie(res.Header().Get("Set-Cookie"))
		require.NoError(t, err)
		return c
	}
	return caRig{client: werbotv1connect.NewCAServiceClient(srv.Client(), srv.URL), alice: login(t, auth), bob: cookie("bob"), carol: cookie("carol"),
		svc: svc, pool: pool, org: org}
}

func TestCAServiceRPC(t *testing.T) {
	r := newCARig(t)
	client, alice, bob := r.client, r.alice, r.bob
	ctx := context.Background()
	as := func(c *http.Cookie, purpose string) *connect.Request[werbotv1.StartRotationRequest] {
		return withCookie(&werbotv1.StartRotationRequest{Purpose: purpose}, c.Name, c.Value)
	}

	_, err := client.ListCAs(ctx, connect.NewRequest(&werbotv1.ListCAsRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	_, err = client.ListCAs(ctx, withCookie(&werbotv1.ListCAsRequest{}, bob.Name, bob.Value))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = client.StartRotation(ctx, as(bob, CAPurposeHost))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = client.FinishRotation(ctx, withCookie(&werbotv1.FinishRotationRequest{Purpose: CAPurposeHost, Force: true}, bob.Name, bob.Value))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = client.StartRotation(ctx, as(alice, "foo"))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	list, err := client.ListCAs(ctx, withCookie(&werbotv1.ListCAsRequest{}, alice.Name, alice.Value))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetCas(), 4)
	assert.Equal(t, CAPurposeTarget, list.Msg.GetCas()[1].GetPurpose())
	assert.Equal(t, CAPurposeHost, list.Msg.GetCas()[2].GetPurpose())
	assert.Nil(t, list.Msg.GetCas()[2].GetRotationStartedAt())

	start, err := client.StartRotation(ctx, as(alice, CAPurposeHost))
	require.NoError(t, err)
	ca := start.Msg.GetCa()
	assert.Equal(t, "rotating", ca.GetRotationState())
	assert.NotNil(t, ca.GetRotationStartedAt())
	assert.Equal(t, int32(1), ca.GetGeneration())
	assert.NotEmpty(t, ca.GetNextPublicKey())
	_, err = client.StartRotation(ctx, as(alice, CAPurposeHost))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

	fin, err := client.FinishRotation(ctx, withCookie(&werbotv1.FinishRotationRequest{Purpose: CAPurposeHost}, alice.Name, alice.Value))
	require.NoError(t, err)
	assert.Equal(t, "standby", fin.Msg.GetCa().GetRotationState())
	assert.Equal(t, ca.GetNextPublicKey(), fin.Msg.GetCa().GetPublicKey())
	assert.Equal(t, int32(2), fin.Msg.GetCa().GetGeneration())
	assert.Nil(t, fin.Msg.GetCa().GetRotationStartedAt())
	_, err = client.FinishRotation(ctx, withCookie(&werbotv1.FinishRotationRequest{Purpose: CAPurposeHost}, alice.Name, alice.Value))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
}

// No CAService answer carries a sealed CA key or its seed, in any encoding.
func TestCAServiceNoPrivateKeys(t *testing.T) {
	r := newCARig(t)
	ctx := context.Background()
	start, err := r.client.StartRotation(ctx, withCookie(&werbotv1.StartRotationRequest{Purpose: CAPurposeTarget}, r.alice.Name, r.alice.Value))
	require.NoError(t, err)
	list, err := r.client.ListCAs(ctx, withCookie(&werbotv1.ListCAsRequest{}, r.alice.Name, r.alice.Value))
	require.NoError(t, err)
	var answers []byte
	for _, m := range []proto.Message{start.Msg, list.Msg} {
		b, err := protojson.Marshal(m)
		require.NoError(t, err)
		answers = append(answers, b...)
	}

	rows, err := r.pool.Query(ctx, `SELECT org_id, ciphertext, key_id FROM org_ca
		UNION ALL SELECT org_id, next_ciphertext, next_key_id FROM org_ca WHERE next_ciphertext IS NOT NULL
		UNION ALL SELECT $1, ciphertext, key_id FROM oauth_signing_key`, uuid.Nil)
	require.NoError(t, err)
	type sealed struct {
		OrgID uuid.UUID // of no organization: the AS key
		Ct    []byte
		KeyID string
	}
	keys, err := pgx.CollectRows(rows, pgx.RowToStructByPos[sealed])
	require.NoError(t, err)
	for _, k := range keys {
		seed, err := r.svc.cfg.Keys.Open(ctx, k.OrgID, k.Ct, k.KeyID)
		require.NoError(t, err)
		for _, secret := range [][]byte{k.Ct, seed} {
			for _, enc := range [][]byte{secret, []byte(base64.StdEncoding.EncodeToString(secret)), []byte(base64.RawURLEncoding.EncodeToString(secret))} {
				if bytes.Contains(answers, enc) {
					t.Fatal("a CAService answer carries a CA private key")
				}
			}
		}
	}
	assert.Len(t, keys, 5, "user, target and host current, target next, the AS key")
}
