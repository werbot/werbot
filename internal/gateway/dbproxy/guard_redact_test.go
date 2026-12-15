package dbproxy_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// TestGuardRecordRedacts: a querylog line goes through the session's
// Redact hook: its operation text, statement, parameters, database, tables
// and database error hold no credential value; a line without one stays
// whole.
func TestGuardRecordRedacts(t *testing.T) {
	const value = "fake-resolved-value"
	sink := &spySink{}
	redact := func(s string) string { return strings.ReplaceAll(s, value, "[redacted]") }
	g := dbproxy.NewGuard(&gateway.Session{Recording: sink}, gateway.SessionHooks{Redact: redact},
		dbproxy.GuardConfig{Type: "postgres", Metrics: metrics.NewRegistry()})
	g.Log(dbproxy.Entry{Kind: "query", Text: "select 1"})
	g.Log(dbproxy.Entry{Kind: "execute", Text: "alter user app password '" + value + "'", Statement: "s-" + value,
		Params: []string{value, "42"}, DB: "db_" + value, Tables: []string{"t_" + value, "users"}, Error: "role " + value + " refused"})
	g.Close()

	require.Len(t, sink.entries, 2)
	require.Equal(t, "select 1", sink.entries[0].Text, "positive control")
	got := sink.entries[1]
	require.Equal(t, []string{"alter user app password '[redacted]'", "s-[redacted]", "role [redacted] refused"},
		[]string{got.Text, got.Statement, got.Error})
	require.Equal(t, []string{"[redacted]", "42"}, got.Params)
	require.Equal(t, "db_[redacted]", got.DB)
	require.Equal(t, []string{"t_[redacted]", "users"}, got.Tables)
}
