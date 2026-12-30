package dbtest

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// OneRateWindow puts every call that internal/platform/rate counts in the
// database of pool from now on into one window: a test that fills a limit
// passes also when a minute ends meanwhile. A window that does not start with a
// minute is shorter than one and stays, so the test notices a limit for less time.
func OneRateWindow(t testing.TB, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := OwnerPool(t, pool).Exec(t.Context(), `CREATE FUNCTION one_rate_window() RETURNS trigger LANGUAGE plpgsql AS
		'BEGIN
			IF NEW.window_start = date_trunc(''minute'', NEW.window_start) THEN NEW.window_start := ''infinity''; END IF;
			RETURN NEW;
		END';
		CREATE TRIGGER one_rate_window BEFORE INSERT ON rate_limit FOR EACH ROW EXECUTE FUNCTION one_rate_window()`); err != nil {
		t.Fatalf("dbtest: one rate window: %v", err)
	}
}
