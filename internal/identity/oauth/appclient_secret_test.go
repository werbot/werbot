package oauth_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestAppSecretShownOnce: the secret is in the answer that made it and
// nowhere else; the database holds it sealed; a rotation replaces it.
func TestAppSecretShownOnce(t *testing.T) {
	s := newAppStand(t)
	ctx := admin(t, s.fx)
	created, err := s.set(ctx, s.site, nil)
	require.NoError(t, err)
	first := created.GetClientSecret()
	stored, sealed := s.storedSecret(t, s.site)
	require.True(t, first != "" && stored == first, "the stored secret is the one shown")
	assert.False(t, strings.Contains(sealed, first), "the secret is stored in clear text")

	second, err := s.rotate(ctx, s.site)
	require.NoError(t, err)
	assert.True(t, len(second) == len(first) && second != first, "a new secret")
	stored, _ = s.storedSecret(t, s.site)
	assert.True(t, stored == second, "the rotated secret replaces the first")

	got, err := s.get(ctx, s.site)
	require.NoError(t, err)
	assert.NotNil(t, got.GetClient().GetRotatedAt())
	assert.Equal(t, created.GetClient().GetClientId(), got.GetClient().GetClientId())
	again, err := s.set(ctx, s.site, nil)
	require.NoError(t, err)
	assert.Empty(t, again.GetClientSecret())
	for _, answer := range []string{protojson.Format(got), protojson.Format(again)} {
		assert.False(t, strings.Contains(answer, oauth.AppSecretPrefix), "a later answer carries a secret")
	}
	stored, _ = s.storedSecret(t, s.site)
	assert.True(t, stored == second, "an update keeps the secret")
}

// TestAppSecretNotLogged: no secret reaches the log, the audit or an error,
// also when the database refuses the write.
func TestAppSecretNotLogged(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	s := newAppStand(t)
	ctx := admin(t, s.fx)

	_, err := s.set(ctx, s.site, nil)
	require.NoError(t, err)
	_, err = s.rotate(ctx, s.site)
	require.NoError(t, err)
	_, err = dbtest.OwnerPool(t, s.app).Exec(t.Context(), "ALTER TABLE oidc_app_client ADD CONSTRAINT refuse CHECK (false) NOT VALID")
	require.NoError(t, err)
	_, setErr := s.set(ctx, s.addApp(t, s.fx, oauth.App{Origin: testAppOrigin, RedirectPath: "/"}, nil), nil)
	require.Equal(t, connect.CodeInternal, connect.CodeOf(setErr))
	_, rotateErr := s.rotate(ctx, s.site)
	require.Equal(t, connect.CodeInternal, connect.CodeOf(rotateErr))

	require.Contains(t, errorChain(setErr), "refuse", "the cause is in the chain")

	slog.Info("log control")
	require.Contains(t, logs.String(), "log control")
	var audit string
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT string_agg(e::text, ' ') FROM audit_event e").Scan(&audit))
	require.Contains(t, audit, "idp.client.rotate_secret")
	for name, text := range map[string]string{"log": logs.String(), "audit": audit,
		"set error": errorChain(setErr), "rotate error": errorChain(rotateErr)} {
		assert.False(t, strings.Contains(text, oauth.AppSecretPrefix), "%s carries a secret", name)
	}
}

// errorChain is the text of err and of every error it wraps: the client sees
// the first, the server logs the rest.
func errorChain(err error) (text string) {
	for ; err != nil; err = errors.Unwrap(err) {
		text += fmt.Sprintf("%+v\n", err)
	}
	return text
}

// TestSetAppClientConcurrent: of parallel first calls one creates the client
// and shows its secret, the others update it.
func TestSetAppClientConcurrent(t *testing.T) {
	s := newAppStand(t)
	ctx := admin(t, s.fx)
	secrets, errs := make([]string, 8), make([]error, 8)
	var wg sync.WaitGroup
	for i := range secrets {
		wg.Go(func() {
			res, err := s.set(ctx, s.site, nil)
			secrets[i], errs[i] = res.GetClientSecret(), err
		})
	}
	wg.Wait()
	stored, _ := s.storedSecret(t, s.site)
	shown := 0
	for i, secret := range secrets {
		require.NoError(t, errs[i])
		if secret != "" {
			shown++
			assert.True(t, secret == stored, "the shown secret is the stored one")
		}
	}
	assert.Equal(t, 1, shown)
}

// TestAppClientAuditRollback: a change whose audit event cannot be written
// does not happen: no client, no new address, no new secret, no deletion.
func TestAppClientAuditRollback(t *testing.T) {
	s := newAppStand(t)
	ctx := admin(t, s.fx)
	_, err := s.set(ctx, s.site, nil)
	require.NoError(t, err)
	_, err = s.rotate(ctx, s.site)
	require.NoError(t, err, "positive control: the audit is written")
	before := s.clientRow(t, s.site)
	bare := s.addApp(t, s.fx, oauth.App{Origin: testAppOrigin, RedirectPath: "/"}, nil)
	_, err = dbtest.OwnerPool(t, s.app).Exec(t.Context(), "ALTER TABLE audit_event ADD CONSTRAINT refuse CHECK (action NOT LIKE 'idp.client.%') NOT VALID")
	require.NoError(t, err)

	_, err = s.set(ctx, bare, nil)
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err), "create")
	assert.Empty(t, s.clientRow(t, bare))
	_, err = s.set(ctx, s.site, new(false), testAppOrigin+"/other")
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err), "update")
	secret, err := s.rotate(ctx, s.site)
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err), "rotate")
	assert.True(t, secret == "", "a refused rotation answers a secret")
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(s.remove(ctx, s.site)), "delete")
	assert.True(t, before == s.clientRow(t, s.site), "the stored client changed")

	_, err = dbtest.OwnerPool(t, s.app).Exec(t.Context(), "ALTER TABLE audit_event DROP CONSTRAINT refuse")
	require.NoError(t, err)
	require.NoError(t, s.remove(ctx, s.site), "positive control: the same call with an audit")
}
