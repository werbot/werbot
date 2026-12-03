package credential_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// TestSetCredentialSSHCA: ssh_ca stores no value (an empty sealed value);
// any value is refused without being echoed; other kinds still refuse an
// empty value.
func TestSetCredentialSSHCA(t *testing.T) {
	e := setup(t)
	svc := credential.New(e.pool, box(t, key(1)))

	require.NoError(t, svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialSSHCA, nil))
	kinds, err := svc.Kinds(e.ctx, e.org, []uuid.UUID{e.res}, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]connector.CredentialKind{e.res: connector.CredentialSSHCA}, kinds)
	got, err := svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, connector.CredentialSSHCA, got.Kind)
	assert.Empty(t, got.Value)

	err = svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialSSHCA, []byte("x-value-1"))
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.ErrorContains(t, err, "ssh_ca takes no value")
	if strings.Contains(err.Error(), "x-value-1") {
		t.Fatal("the error echoes the value")
	}

	for _, kind := range []connector.CredentialKind{connector.CredentialPassword, connector.CredentialPrivateKey} {
		err = svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, kind, nil)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, kind)
		assert.ErrorContains(t, err, "credential value is empty", kind)
	}
	got, err = svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, connector.CredentialSSHCA, got.Kind, "a refused Set keeps the stored credential")
}
