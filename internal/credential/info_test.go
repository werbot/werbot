package credential_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// poolEnv is setup with the resource in a pool and a stored primary password.
func poolEnv(t *testing.T) (env, *credential.Service, uuid.UUID) {
	t.Helper()
	e := setup(t)
	gw := dbtest.Gateway(t, e.pool, e.org, "gw")
	_, err := e.sys.Exec(context.Background(), "UPDATE resource SET gateway_id = $1, agent_readonly_status = 'ok' WHERE id = $2", gw, e.res)
	require.NoError(t, err)
	svc := credential.New(e.pool, box(t, key(1)))
	require.NoError(t, svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialPassword, []byte("old-pw")))
	return e, svc, gw
}

// replace runs Replace in its own transaction of the organization, as the
// module host's.
func replace(t *testing.T, e env, svc *credential.Service, gw uuid.UUID, slot string, value []byte, version int64) error {
	t.Helper()
	return dbx.InOrg(context.Background(), e.pool, e.org, uuid.Nil, func(tx pgx.Tx) error {
		return svc.Replace(context.Background(), tx, e.org, gw, e.res, slot, value, version)
	})
}

func (e env) count(t *testing.T, sql string, args ...any) (n int) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

// TestInfoReplace: Info is the credential of a resource of the pool with the
// probe version max(credential, resource updated_at); Replace swaps the
// stored password only at that version, without touching the agent check or
// writing an audit event.
func TestInfoReplace(t *testing.T) {
	e, svc, gw := poolEnv(t)
	ctx := context.Background()
	info, err := svc.Info(ctx, e.org, gw, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	var cred, res time.Time
	require.NoError(t, e.sys.QueryRow(ctx, `SELECT c.updated_at, r.updated_at FROM credential c JOIN resource r ON r.id = c.resource_id
		WHERE c.resource_id = $1 AND c.slot = 'primary'`, e.res).Scan(&cred, &res))
	assert.Equal(t, max(cred.UnixMicro(), res.UnixMicro()), info.Version)
	assert.Equal(t, "password", info.Kind)
	assert.False(t, info.Ref)
	assert.NotEqual(t, uuid.Nil, info.ID)

	_, err = svc.Info(ctx, e.org, uuid.New(), e.res, credential.SlotPrimary)
	require.ErrorIs(t, err, apperr.ErrNotFound, "another pool")
	_, err = svc.Info(ctx, uuid.New(), gw, e.res, credential.SlotPrimary)
	require.ErrorIs(t, err, apperr.ErrNotFound, "another organization")

	audits := e.count(t, "SELECT count(*) FROM audit_event")
	require.ErrorIs(t, replace(t, e, svc, gw, credential.SlotPrimary, []byte("new-pw"), info.Version-1), sdk.ErrCredentialChanged)
	sec, err := svc.Reveal(ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, "old-pw", string(sec.Value), "a stale version changes nothing")

	require.NoError(t, replace(t, e, svc, gw, credential.SlotPrimary, []byte("new-pw"), info.Version), "positive control")
	sec, err = svc.Reveal(ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, "new-pw", string(sec.Value))
	moved, err := svc.Info(ctx, e.org, gw, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Greater(t, moved.Version, info.Version)
	assert.Equal(t, audits, e.count(t, "SELECT count(*) FROM audit_event"), "the module audits, not the core")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM resource WHERE id = $1 AND agent_readonly_status = 'ok'", e.res))

	_, err = e.sys.Exec(ctx, "UPDATE resource SET updated_at = now() + interval '1 minute' WHERE id = $1", e.res)
	require.NoError(t, err)
	edited, err := svc.Info(ctx, e.org, gw, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Greater(t, edited.Version, moved.Version, "a resource edit moves the version")
	require.ErrorIs(t, replace(t, e, svc, gw, credential.SlotPrimary, []byte("x"), moved.Version), sdk.ErrCredentialChanged)
	require.ErrorIs(t, replace(t, e, svc, uuid.New(), credential.SlotPrimary, []byte("x"), edited.Version), apperr.ErrNotFound)
}

// TestReplaceOnlyStoredPassword: Replace refuses another slot, another kind
// and a secret store reference.
func TestReplaceOnlyStoredPassword(t *testing.T) {
	e, svc, gw := poolEnv(t)
	ctx := context.Background()
	version := func() int64 {
		info, err := svc.Info(ctx, e.org, gw, e.res, credential.SlotPrimary)
		require.NoError(t, err)
		return info.Version
	}
	require.ErrorIs(t, replace(t, e, svc, gw, credential.SlotAgentReadonly, []byte("x"), version()), sdk.ErrInvalidCredential)
	require.ErrorIs(t, replace(t, e, svc, gw, credential.SlotAdmin, []byte("x"), version()), sdk.ErrInvalidCredential)

	_, err := e.sys.Exec(ctx, "UPDATE credential SET kind = 'private_key' WHERE resource_id = $1", e.res)
	require.NoError(t, err)
	require.ErrorIs(t, replace(t, e, svc, gw, credential.SlotPrimary, []byte("x"), version()), sdk.ErrInvalidCredential)

	_, err = e.sys.Exec(ctx, "UPDATE credential SET kind = 'password', ref = 'vault://kv/db', ciphertext = NULL, key_id = NULL WHERE resource_id = $1", e.res)
	require.NoError(t, err)
	info, err := svc.Info(ctx, e.org, gw, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.True(t, info.Ref)
	require.ErrorIs(t, replace(t, e, svc, gw, credential.SlotPrimary, []byte("x"), info.Version), sdk.ErrInvalidCredential)
}

// TestReplaceLocksResource: a resource edit cannot commit between the version
// check of Replace and its commit; it waits for Replace, and a Replace after
// it at the old version is ErrCredentialChanged.
func TestReplaceLocksResource(t *testing.T) {
	e, svc, gw := poolEnv(t)
	ctx := context.Background()
	info, err := svc.Info(ctx, e.org, gw, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	edit := func() error {
		return pgx.BeginFunc(ctx, e.sys, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '200ms'"); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "UPDATE resource SET updated_at = now() + interval '1 minute' WHERE id = $1", e.res)
			return err
		})
	}

	require.NoError(t, dbx.InOrg(ctx, e.pool, e.org, uuid.Nil, func(tx pgx.Tx) error {
		require.NoError(t, svc.Replace(ctx, tx, e.org, gw, e.res, credential.SlotPrimary, []byte("new-pw"), info.Version))
		var pgErr *pgconn.PgError
		require.ErrorAs(t, edit(), &pgErr, "the edit waits for Replace")
		assert.Equal(t, "55P03", pgErr.Code)
		return nil
	}))

	require.NoError(t, edit(), "after the commit the edit goes through")
	require.ErrorIs(t, replace(t, e, svc, gw, credential.SlotPrimary, []byte("x"), info.Version), sdk.ErrCredentialChanged)
}
