package oauth_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/keystore/keystoretest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/pgnotify"
)

// storeStand is a stand whose keys sign through a key store registry with
// the in-memory kind "test".
type storeStand struct {
	stand
	st     *keystoretest.Store
	stores *keystore.Registry
}

func newStoreStand(t *testing.T) storeStand {
	t.Helper()
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	st := keystoretest.New("test")
	stores := keystore.NewRegistry(metrics.NewRegistry())
	require.NoError(t, stores.Add(st, func() (bool, bool) { return true, true }))
	require.NoError(t, oauth.EnsureSigningKey(context.Background(), app, testBox(t)))
	keys, err := oauth.LoadKeys(context.Background(), app, testBox(t), stores)
	require.NoError(t, err)
	p, srv := serveProvider(t, app, keys, nil, "")
	s := stand{p: p, keys: keys, key: keys.Signing(time.Now()), app: app, pool: pool, srv: srv, fx: dbtest.Seed(t, pool)}
	return storeStand{stand: s, st: st, stores: stores}
}

// storeKey is a new key of org in the "test" store.
func (s storeStand) storeKey(t *testing.T, org uuid.UUID) oauth.NewKey {
	t.Helper()
	ref, pub, err := s.stores.Create(context.Background(), "test", org, keystore.Name("oauth", time.Now()))
	require.NoError(t, err)
	return oauth.NewKey{KeyStore: "test", KeyRef: ref, OrgID: &org, Public: pub}
}

// inTx runs fn in a transaction of pool and commits it.
func inTx[T any](t *testing.T, pool *pgxpool.Pool, fn func(pgx.Tx) (T, error)) (T, error) {
	t.Helper()
	var out T
	err := pgx.BeginFunc(context.Background(), pool, func(tx pgx.Tx) (err error) {
		out, err = fn(tx)
		return err
	})
	return out, err
}

func start(t *testing.T, pool *pgxpool.Pool, k oauth.NewKey, now time.Time) (oauth.KeyState, error) {
	t.Helper()
	return inTx(t, pool, func(tx pgx.Tx) (oauth.KeyState, error) { return oauth.StartRotation(context.Background(), tx, k, now) })
}

func finish(t *testing.T, pool *pgxpool.Pool, force bool, now time.Time) (oauth.KeyState, error) {
	t.Helper()
	return inTx(t, pool, func(tx pgx.Tx) (oauth.KeyState, error) {
		return oauth.FinishRotation(context.Background(), tx, force, now)
	})
}

// jwksKids are the kids /oauth/keys serves, in order.
func jwksKids(t *testing.T, srv string) []string {
	t.Helper()
	body, _ := getJSON(t, srv+"/oauth/keys")
	var set jose.JSONWebKeySet
	require.NoError(t, json.Unmarshal(body, &set))
	kids := make([]string, len(set.Keys))
	for i, k := range set.Keys {
		assert.Equal(t, "ES256", k.Algorithm)
		kids[i] = k.KeyID
	}
	return kids
}

// TestOAuthKeyRotation: a rotation into a key store serves both keys, signs
// with the next one only after RotationSettle, keeps tokens of the old key
// valid and finishes only after RotationSettle + OAuthKeyGrace.
func TestOAuthKeyRotation(t *testing.T) {
	s := newStoreStand(t)
	ctx := context.Background()
	old := s.key
	oldToken, err := s.keys.SignJWT(map[string]any{"sub": "before"})
	require.NoError(t, err)
	code, verifier := login(t, s.stand, s.fx.MemberID)
	tr := exchangeCode(t, s.srv, code, verifier, testRedirect)
	require.Equal(t, http.StatusOK, tr.Status, tr.Error)

	now := time.Now()
	st, err := start(t, s.pool, s.storeKey(t, s.fx.OrgID), now)
	require.NoError(t, err)
	assert.Equal(t, "rotating", st.RotationState)
	assert.Equal(t, "test", st.NextKeyStore)
	require.NoError(t, s.keys.Reload(ctx))
	kids := jwksKids(t, s.srv.URL)
	require.Len(t, kids, 2)
	assert.Equal(t, old.ID(), kids[0])
	assert.NotEqual(t, kids[0], kids[1])

	assert.Equal(t, old.ID(), s.keys.Signing(now.Add(30*time.Second)).ID(), "the current key signs while the rotation settles")
	next := s.keys.Signing(now.Add(oauth.RotationSettle + time.Second))
	assert.Equal(t, kids[1], next.ID())
	signs := s.st.Signs.Load()
	token, err := next.SignJWT(map[string]any{"sub": "after"})
	require.NoError(t, err)
	assert.Equal(t, signs+1, s.st.Signs.Load())
	assert.Equal(t, kids[1], verifyJWT(t, token, next.Public()))
	assert.Equal(t, old.ID(), verifyJWT(t, oldToken, old.Public()))
	_, err = s.p.VerifyAccessToken(ctx, tr.AccessToken)
	require.NoError(t, err, "a token of the old key still verifies")

	_, err = start(t, s.pool, s.storeKey(t, s.fx.OrgID), now)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	require.ErrorContains(t, err, "rotation already in progress")

	grace := oauth.RotationSettle + oauth.OAuthKeyGrace
	_, err = finish(t, s.pool, false, now.Add(grace-time.Minute))
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	require.ErrorContains(t, err, "tokens signed by the previous key are still valid")
	st, err = finish(t, s.pool, false, now.Add(grace+time.Minute))
	require.NoError(t, err)
	assert.Equal(t, oauth.KeyState{Generation: 2, PublicJWK: st.PublicJWK, KeyStore: "test", RotationState: "standby"}, st)
	require.NoError(t, s.keys.Reload(ctx))
	assert.Equal(t, []string{kids[1]}, jwksKids(t, s.srv.URL))
	read, err := oauth.ReadState(ctx, s.app)
	require.NoError(t, err)
	assert.Equal(t, st, read)

	_, err = finish(t, s.pool, true, now)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	require.ErrorContains(t, err, "no rotation in progress")
}

// TestOAuthRotationBackToBuiltin: a store key rotates back to a built-in
// key; once finished the row names no store and no organization.
func TestOAuthRotationBackToBuiltin(t *testing.T) {
	s := newStoreStand(t)
	_, err := start(t, s.pool, s.storeKey(t, s.fx.OrgID), time.Now())
	require.NoError(t, err)
	_, err = finish(t, s.pool, true, time.Now())
	require.NoError(t, err)

	other := dbtest.Org(t, s.pool)
	_, err = start(t, s.pool, s.storeKey(t, other), time.Now())
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "a store of another organization")
	k, err := oauth.GenerateKey(testBox(t))
	require.NoError(t, err)
	_, err = start(t, s.pool, k, time.Now())
	require.NoError(t, err)
	st, err := finish(t, s.pool, true, time.Now())
	require.NoError(t, err)
	assert.Empty(t, st.KeyStore)
	assert.Equal(t, 3, st.Generation)
	var orgless bool
	require.NoError(t, s.pool.QueryRow(context.Background(), `SELECT org_id IS NULL AND key_ref IS NULL FROM oauth_signing_key`).Scan(&orgless))
	assert.True(t, orgless)
	require.NoError(t, s.keys.Reload(context.Background()))
	_, err = s.keys.SignJWT(map[string]any{"sub": "builtin"})
	require.NoError(t, err)
}

// TestOAuthKeysReloadOnNotify: a rotation on replica A reaches replica B
// through werbot_oauth_key_changed.
func TestOAuthKeysReloadOnNotify(t *testing.T) {
	s := newStoreStand(t)
	b, err := oauth.LoadKeys(context.Background(), s.app, testBox(t), s.stores)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	listening := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = pgnotify.Listen(ctx, s.app, map[string]func(string){pgnotify.OAuthKeyChanged: func(string) { _ = b.Reload(ctx) }},
			func() { listening <- struct{}{} }, func() {})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	<-listening

	_, err = start(t, s.pool, s.storeKey(t, s.fx.OrgID), time.Now())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(b.All()) == 2 }, 2*time.Second, 10*time.Millisecond)
	_, err = finish(t, s.pool, true, time.Now())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(b.All()) == 1 }, 2*time.Second, 10*time.Millisecond)
}

// rotateIntoStore moves the AS key of s into the "test" store (forced finish).
func rotateIntoStore(t *testing.T, s storeStand) {
	t.Helper()
	_, err := start(t, s.pool, s.storeKey(t, s.fx.OrgID), time.Now())
	require.NoError(t, err)
	_, err = finish(t, s.pool, true, time.Now())
	require.NoError(t, err)
	require.NoError(t, s.keys.Reload(context.Background()))
}

// TestTokenSignedByKeyStore: after a rotation into a key store, the token
// endpoint signs with the store key and SignJWT verifies by the JWKS.
func TestTokenSignedByKeyStore(t *testing.T) {
	s := newStoreStand(t)
	rotateIntoStore(t, s)
	kid := s.keys.Signing(time.Now()).ID()
	require.NotEqual(t, s.key.ID(), kid)

	code, verifier := login(t, s.stand, s.fx.MemberID)
	tr := exchangeCode(t, s.srv, code, verifier, testRedirect)
	require.Equal(t, http.StatusOK, tr.Status, tr.Error)
	jws, err := jose.ParseSigned(tr.AccessToken, []jose.SignatureAlgorithm{jose.ES256})
	require.NoError(t, err)
	assert.Equal(t, kid, jws.Signatures[0].Header.KeyID)
	_, err = s.p.VerifyAccessToken(context.Background(), tr.AccessToken)
	require.NoError(t, err)

	token, err := s.keys.SignJWT(map[string]any{"sub": "s"})
	require.NoError(t, err)
	body, _ := getJSON(t, s.srv.URL+"/oauth/keys")
	var set jose.JSONWebKeySet
	require.NoError(t, json.Unmarshal(body, &set))
	keys := set.Key(kid)
	require.Len(t, keys, 1)
	assert.Equal(t, kid, verifyJWT(t, token, keys[0].Key))
}

// TestOAuthKeyStoreUnavailable: a failing store answers /oauth/token with a
// bare server_error; tokens issued before verify without a store call.
func TestOAuthKeyStoreUnavailable(t *testing.T) {
	s := newStoreStand(t)
	rotateIntoStore(t, s)
	code, verifier := login(t, s.stand, s.fx.MemberID)
	issued := exchangeCode(t, s.srv, code, verifier, testRedirect)
	require.Equal(t, http.StatusOK, issued.Status, issued.Error)

	s.st.Err = errors.New("store secret detail")
	code, verifier = login(t, s.stand, s.fx.MemberID)
	res, err := http.PostForm(s.srv.URL+"/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "client_id": {oauth.ClientCLI}, "code": {code},
		"code_verifier": {verifier}, "redirect_uri": {testRedirect},
	})
	require.NoError(t, err)
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusInternalServerError, res.StatusCode)
	assert.JSONEq(t, `{"error":"server_error"}`, string(body))
	for _, leak := range []string{"store", "test", "secret"} {
		assert.NotContains(t, strings.ToLower(string(body)), leak)
	}
	_, err = s.keys.SignJWT(map[string]any{"sub": "s"})
	require.ErrorIs(t, err, keystore.ErrUnavailable, "SignJWT callers see the key store failure")

	resolves := s.st.Resolves.Load()
	_, err = s.p.VerifyAccessToken(context.Background(), issued.AccessToken)
	require.NoError(t, err, "an earlier token verifies")
	assert.Equal(t, resolves, s.st.Resolves.Load(), "verifying calls no store")
}
