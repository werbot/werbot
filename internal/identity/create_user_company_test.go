package identity

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestCreatedUserSignsInAgain: somebody who signs up with an address of a company that requires
// SSO signs in to the own organization, signs out and signs in again.
func TestCreatedUserSignsInAgain(t *testing.T) {
	svc, pool, _ := newTestService(t)
	company(t, pool)
	var own uuid.UUID
	require.NoError(t, dbx.System(t.Context(), svc.pool, dbx.ReasonModule, func(tx pgx.Tx) error {
		id, err := svc.CreateUserTx(t.Context(), tx, "alice@example.com", "Alice", testPassword)
		if err != nil {
			return err
		}
		own, err = svc.CreateOrganization(t.Context(), tx, "Own", id)
		return err
	}))
	p := signsInTo(t, svc, "alice@example.com", testPassword, own, principal.RoleOwner)
	require.NoError(t, svc.Logout(principal.With(t.Context(), p)))
	signsInTo(t, svc, "alice@example.com", testPassword, own, principal.RoleOwner)
}
