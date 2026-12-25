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

// The http fields of a request line go through Redact too.
func TestGuardRecordRedactsHTTP(t *testing.T) {
	const value = "fake-resolved-value"
	sink := &spySink{}
	redact := func(s string) string { return strings.ReplaceAll(s, value, "[redacted]") }
	g := dbproxy.NewGuard(&gateway.Session{Recording: sink}, gateway.SessionHooks{Redact: redact},
		dbproxy.GuardConfig{Type: "site", Metrics: metrics.NewRegistry()})
	g.Log(dbproxy.Entry{Kind: "request", Method: "GET", Host: "a.example.test", Path: "/ok", Query: "a=***", Body: "plain"})
	g.Log(dbproxy.Entry{Kind: "request", Method: "POST", Host: "h-" + value, Path: "/p/" + value, Query: "q=" + value, Body: "b " + value})
	g.Close()

	require.Len(t, sink.entries, 2)
	require.Equal(t, dbproxy.Entry{Kind: "request", Method: "GET", Host: "a.example.test", Path: "/ok", Query: "a=***", Body: "plain"}, sink.entries[0], "positive control")
	got := sink.entries[1]
	require.Equal(t, []string{"h-[redacted]", "/p/[redacted]", "q=[redacted]", "b [redacted]"}, []string{got.Host, got.Path, got.Query, got.Body})
}
