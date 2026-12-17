package dbtest

import (
	"testing"

	"github.com/peterldowns/pgtestdb"
)

// Empty creates a database with no migrations applied and returns its URL.
// pgtestdb drops it when the test ends.
func Empty(t testing.TB) (url string) {
	t.Helper()
	return pgtestdb.Custom(t, cluster, pgtestdb.NoopMigrator{}).URL()
}
