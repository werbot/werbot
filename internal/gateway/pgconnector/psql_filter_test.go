package pgconnector

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// psql through a filtered session prints the masked text cell and an
// int8 the filter changed as NULL (empty), and the same query straight
// through the connector prints the values (G13). psql must
// be on PATH in CI; elsewhere the test skips without it.
func TestPsqlFilteredCells(t *testing.T) {
	psql, err := exec.LookPath("psql")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("psql is required in CI")
		}
		t.Skip("psql is not on PATH")
	}
	cfg, secret := realPG(t)
	sql := "select 'bob' as name, '" + testPAN + "'::text as card, " + testPAN + "::int8 as n"
	run := func(p *proxy) string {
		out, err := exec.CommandContext(t.Context(), psql, "-X", "-A", "-t", "-c", sql, p.connectURL(cfg.GetDatabase())).CombinedOutput() //nolint:gosec // the test's own psql and query
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	require.Equal(t, "bob|"+testPAN+"|"+testPAN, run(serveProxy(t.Context(), t, testResource(t, cfg), secret)), "positive control")
	require.Equal(t, "bob|[pan]|", run(serveProxy(t.Context(), t, testResource(t, cfg), secret, withFilter(&panFilter{}))))
}
