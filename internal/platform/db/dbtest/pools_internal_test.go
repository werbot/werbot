package dbtest

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestFixturesRole: fixtures write as werbot_system, on an OwnerPool as werbot_owner.
func TestFixturesRole(t *testing.T) {
	pool, _ := New(t)
	for want, p := range map[string]*pgxpool.Pool{"werbot_system": pool, "werbot_owner": OwnerPool(t, pool)} {
		var got string
		if err := asSystem(p, func(tx pgx.Tx) error {
			return tx.QueryRow(t.Context(), "SELECT current_user::text").Scan(&got)
		}); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("fixtures write as %s, want %s", got, want)
		}
	}
}
