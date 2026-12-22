package app

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"testing/fstest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/tunnel"
	"github.com/werbot/werbot/sdk"
)

// TestGatewayGetsNoCredentialWithoutKey: when the key of an organization is
// gone, its gateways get an error for each secret they ask for, never an empty
// one, and those of another organization keep getting theirs.
func TestGatewayGetsNoCredentialWithoutKey(t *testing.T) {
	s := newMCPStage(t)
	ctx, creds := t.Context(), s.stage4.d.Credential
	require.NoError(t, creds.Set(ctx, s.f.OrgID, s.f.ResourceID, credential.SlotPrimary, connector.CredentialPassword, []byte("of A")))
	require.NoError(t, creds.SetAdmin(ctx, s.f.OrgID, s.f.ResourceID, "root", connector.CredentialPassword, []byte("admin of A"), ""))
	store := s.storeOf(t, "main", "approle", s.f.GatewayID)
	b := dbtest.Org(t, s.pool)
	resB := dbtest.Resource(t, s.pool, b, "web-b", nil)
	require.NoError(t, creds.Set(ctx, b, resB, credential.SlotPrimary, connector.CredentialPassword, []byte("of B")))

	session := func(org, res uuid.UUID) func() (string, error) {
		return func() (string, error) {
			sec, err := s.d.Credentials.Reveal(ctx, tunnel.SessionStart{OrgID: org, ResourceID: res}, "ssh")
			return string(sec.Value), err
		}
	}
	ofA := map[string]func() (string, error){
		"session": session(s.f.OrgID, s.f.ResourceID),
		"admin": func() (string, error) {
			sec, err := s.d.Requirements.AdminCredential(ctx, s.f.OrgID, s.f.ResourceID)
			return string(sec.Value), err
		},
		"secret store": func() (string, error) {
			return s.d.SecretStores.AuthSecret(ctx, gwOf(s.f.OrgID, s.f.GatewayID, s.f.InstanceID), store)
		},
	}
	for name, ask := range ofA {
		got, err := ask()
		require.NoError(t, err, name)
		require.NotEmpty(t, got, name)
	}

	tag, err := s.sys.Exec(ctx, "DELETE FROM org_key WHERE org_id = $1", s.f.OrgID)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	s.stage4.d.Keys.ForgetAll()
	for name, ask := range ofA {
		got, err := ask()
		assert.Empty(t, got, name)
		wantConnect(t, apperr.ToConnect(err), connect.CodeFailedPrecondition, "the secret cannot be decrypted")
	}
	got, err := session(b, resB)()
	require.NoError(t, err)
	assert.Equal(t, "of B", got)
}

// TestServeClosesKeysLast: a job that still runs while the server stops gets a
// key that is not cached; the keys end when everything else has.
func TestServeClosesKeysLast(t *testing.T) {
	pool, _ := dbtest.New(t)
	a, b := dbtest.Org(t, pool), dbtest.Org(t, pool)
	login := dbtest.LoginPool(t, pool)
	cfg := config.Config{HTTPAddr: freeAddr(t), WebEmbedded: true}
	withTestDefaults(t, &cfg)
	o := testServeOpts(t, cfg, pool)
	var jobErr error
	h := blockingHandler{Handler: slog.NewTextHandler(io.Discard, nil), started: make(chan struct{}), release: make(chan struct{}), ctxErr: &jobErr}
	hosts := make(chan sdk.Host, 1)
	mod := sdk.Module{Name: "keys", Init: func(_ context.Context, h sdk.Host) error { hosts <- h; return nil }}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg, slog.New(h), pool, []sdk.Module{mod}, fstest.MapFS{}, o) }()
	waitHealthz(t, cfg.HTTPAddr, done)
	host := <-hosts
	enqueueMail(t, pool, o.Box)
	select {
	case <-h.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the job did not start")
	}

	cancel()
	require.Eventually(t, func() bool { // the server waits for the job only
		var n int
		require.NoError(t, login.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND query LIKE 'LISTEN%'").Scan(&n))
		return n == 0 && !answers200(cfg.HTTPAddr, "/healthz")
	}, 10*time.Second, 20*time.Millisecond)
	_, _, err := host.SealOrg(t.Context(), a, []byte("x"))
	require.NoError(t, err)
	close(h.release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not return")
	}
	require.NoError(t, jobErr)
	_, _, err = host.SealOrg(t.Context(), b, []byte("x"))
	require.ErrorContains(t, err, "closed pool")
}
