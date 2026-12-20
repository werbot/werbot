package identity

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/webauthntest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestFactorsDuringAccountDeletion: alice registers a passkey or replaces the
// recovery codes while the account is deleted: both wait before they touch the
// ceremony and the old codes, which the cascade deletes, and then fail.
func TestFactorsDuringAccountDeletion(t *testing.T) {
	for name, prepare := range map[string]func(t *testing.T, s deletionStand, p principal.Principal) func() error{
		"recovery codes": func(t *testing.T, s deletionStand, p principal.Principal) func() error {
			generate := func() error { _, err := s.svc.GenerateRecoveryCodes(s.ctx, p); return err }
			require.NoError(t, generate(), "control: the codes to replace")
			return generate
		},
		"passkey": func(t *testing.T, s deletionStand, p principal.Principal) func() error {
			opts, err := s.svc.BeginWebAuthnRegistration(s.ctx, p)
			require.NoError(t, err)
			attestation := webauthntest.New(t, testOrigin).Create(opts)
			return func() error {
				_, err := s.svc.FinishWebAuthnRegistration(s.ctx, p, "YubiKey", attestation)
				return err
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newDeletionStand(t)
			p, ok := principal.From(s.ctx)
			require.True(t, ok)
			err := lockedDuring(t, s.pool, prepare(t, s, p), "the cascade reaches the rows without a deadlock", s.locked, s.deleted)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "40P01")
			assert.False(t, s.exists(t))
		})
	}
}
