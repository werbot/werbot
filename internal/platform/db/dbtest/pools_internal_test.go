package dbtest

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestFixturesRole: fixtures write as werbot_system, on an OwnerPool too
// once werbot_system has rights (00760); before that as werbot_owner.
func TestFixturesRole(t *testing.T) {
	pool, _ := New(t)
	owner := OwnerPool(t, pool)
	role := func(p *pgxpool.Pool) (got string) {
		t.Helper()
		if err := asSystem(p, func(tx pgx.Tx) error {
			return tx.QueryRow(t.Context(), "SELECT current_user::text").Scan(&got)
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	for name, p := range map[string]*pgxpool.Pool{"app pool": pool, "owner pool": owner} {
		if got := role(p); got != "werbot_system" {
			t.Errorf("fixtures on the %s write as %s, want werbot_system", name, got)
		}
	}
	// The rights werbot_system lacks below 00760.
	if _, err := owner.Exec(t.Context(), "REVOKE INSERT ON organization FROM werbot_system"); err != nil {
		t.Fatal(err)
	}
	if got := role(owner); got != "werbot_owner" {
		t.Errorf("fixtures on the owner pool below 00760 write as %s, want werbot_owner", got)
	}
}
