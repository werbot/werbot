package credential_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

const testKubeconfig = `{"contexts":[{"name":"a","context":{"user":"u"}}],"users":[{"name":"u","user":{"token":"tok3n-marker"}}]}`

func TestSetKubeconfigCredential(t *testing.T) {
	e := setup(t)
	svc := newService(t, e.pool, box(t, key(1)))
	set := func(v string) error {
		return svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialKubeconfig, []byte(v))
	}
	// No assertion prints an error of a value: it must not show a token.
	require.True(t, set(testKubeconfig) == nil, "positive control")
	got, err := svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.True(t, err == nil, "reveal")
	assert.Equal(t, connector.CredentialKubeconfig, got.Kind)
	assert.True(t, string(got.Value) == testKubeconfig, "the file as it is")

	err = set(strings.Replace(testKubeconfig, `"token"`, `"exec":{},"token"`, 1))
	require.True(t, errors.Is(err, apperr.ErrInvalidArgument), "an invalid argument")
	assert.True(t, err.Error() == "invalid argument: kubeconfig exec plugins are not allowed", "the text of the refusal")
	assert.False(t, strings.Contains(err.Error(), "tok3n-marker"), "the token in the error")
}

// The CHECK of credential.kind has kubeconfig since migration 01002: the
// stage adds none.
func TestMigrationCredentialKindKubeconfig(t *testing.T) {
	e := setup(t)
	insert := func(kind string) error {
		_, err := dbtest.SystemPool(t, e.pool).Exec(context.Background(), `INSERT INTO credential (org_id, resource_id, slot, kind, ciphertext, key_id)
			VALUES ($1, $2, $3, $4, '\x00', 'k')`, e.org, e.res, "primary", kind)
		return err
	}
	var pgErr *pgconn.PgError
	require.ErrorAs(t, insert("bogus"), &pgErr)
	assert.Equal(t, "23514", pgErr.Code, "control: the CHECK holds")
	assert.NoError(t, insert("kubeconfig"))
}
