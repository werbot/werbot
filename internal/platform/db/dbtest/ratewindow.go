package dbtest

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// OneRateWindow puts every call that internal/platform/rate counts in the
// database of pool from now on into one window: a test that fills a limit
// passes also when a minute ends meanwhile.
func OneRateWindow(t testing.TB, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := OwnerPool(t, pool).Exec(t.Context(), `CREATE FUNCTION one_rate_window() RETURNS trigger LANGUAGE plpgsql AS
		'BEGIN NEW.window_start := ''infinity''; RETURN NEW; END';
		CREATE TRIGGER one_rate_window BEFORE INSERT ON rate_limit FOR EACH ROW EXECUTE FUNCTION one_rate_window()`); err != nil {
		t.Fatalf("dbtest: one rate window: %v", err)
	}
}
