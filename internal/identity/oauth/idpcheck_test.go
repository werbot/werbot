package oauth_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/identity/oidclogin"
	"github.com/werbot/werbot/internal/identity/oidclogin/oidctest"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/keystore"
)

// idpStand is a provider whose refreshes ask the member's IdP (an oidctest
// OP) through oidclogin.RecheckUser, as the server wires it.
func idpStand(t *testing.T) (stand, *oidctest.OP) {
	t.Helper()
	ctx := context.Background()
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	fx := seedFixture(t, pool)
	box := testBox(t)
	keys := loadKeys(t, app)
	op := oidctest.NewOP(t)
	orgKeys, err := orgkey.New(ctx, app, box)
	require.NoError(t, err)
	t.Cleanup(orgKeys.Close)
	svc := identity.New(app, &dbtest.Mails{}, identity.Config{WebURL: testWebURL, Box: box, Keys: orgKeys})
	store := oidclogin.NewStore(app, orgKeys, svc)
	idp, err := store.Create(ctx, fx.Principal(fx.OwnerID), oidclogin.IdP{Name: "corp", Issuer: op.URL,
		ClientID: oidctest.ClientID, ClientSecret: oidctest.ClientSecret, Scopes: oidclogin.DefaultScopes, Enabled: true})
	require.NoError(t, err)
	sealed, keyID, err := store.SealRefresh(ctx, fx.OrgID, op.Refresh("sub-m"))
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO user_idp_link (user_id, idp_id, org_id, subject, refresh_ciphertext, key_id)
		VALUES ($1, $2, $3, 'sub-m', $4, $5)`, fx.MemberID, idp.ID, fx.OrgID, sealed, keyID)
	require.NoError(t, err)

	cfg := oidclogin.Config{WebURL: testWebURL, HTTPClient: op.Client()}
	check := func(ctx context.Context, orgID, userID uuid.UUID) error {
		return oidclogin.RecheckUser(ctx, store, svc, cfg, orgID, userID)
	}
	p, srv := serveChecked(t, app, pool, keys, check)
	return stand{p: p, keys: keys, key: keys.Signing(time.Now()), app: app, pool: pool, srv: srv, fx: fx}, op
}

// serveChecked is serveProvider whose refreshes call check.
func serveChecked(t *testing.T, app, pool *pgxpool.Pool, keys *oauth.Keys, check func(context.Context, uuid.UUID, uuid.UUID) error) (*oauth.Provider, *httptest.Server) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p, err := oauth.New(app, keys, dbUsers{pool}, nil, oauth.Config{Issuer: "http://" + ln.Addr().String(), WebURL: testWebURL, IdPCheck: check})
	require.NoError(t, err)
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: clientip.Middleware(nil)(p.Handler())}} //nolint:gosec // test server
	srv.Start()
	t.Cleanup(srv.Close)
	return p, srv
}

// TestTokenSlowestAnswer: a refresh that takes all the time it has, before a key store that
// takes all of its own for both signatures, is answered within the 30 s that the CLI waits.
func TestTokenSlowestAnswer(t *testing.T) {
	t.Parallel()
	s := newStoreStand(t)
	rotateIntoStore(t, s)
	old := newSession(t, s.stand).RefreshToken
	_, s.srv = serveChecked(t, s.app, s.pool, s.keys, func(ctx context.Context, _, _ uuid.UUID) error {
		end, _ := ctx.Deadline()
		time.Sleep(time.Until(end) - 2*time.Second)
		return nil
	})
	s.st.Delay = keystore.SignTimeout - 500*time.Millisecond
	signs, begin := s.st.Signs.Load(), time.Now()
	got := refresh(t, s.stand, old)
	require.Equal(t, http.StatusOK, got.Status, got.Error)
	assert.Equal(t, signs+2, s.st.Signs.Load())
	assert.Less(t, time.Since(begin), 25*time.Second)
}

func TestCLIRefreshRechecksIdP(t *testing.T) {
	s, op := idpStand(t)
	tr := newSession(t, s)
	op.Disable("sub-m")

	tr = refresh(t, s, tr.RefreshToken)
	require.Equal(t, http.StatusOK, tr.Status, "a link checked just now is not asked")

	exec(t, s, "UPDATE user_idp_link SET last_checked_at = now() - interval '2 hours'")
	op.SetDown(true)
	tr = refresh(t, s, tr.RefreshToken)
	require.Equal(t, http.StatusOK, tr.Status, "an unreachable IdP does not stop the renewal")
	reason, _ := session(t, s)
	assert.Empty(t, reason)

	op.SetDown(false)
	exec(t, s, "UPDATE user_idp_link SET last_checked_at = now() - interval '2 hours'") // the last renewal claimed the link
	tr = refresh(t, s, tr.RefreshToken)
	assert.Equal(t, http.StatusBadRequest, tr.Status)
	assert.Equal(t, "invalid_grant", tr.Error)
	reason, _ = session(t, s)
	assert.Equal(t, "idp", reason)
}
