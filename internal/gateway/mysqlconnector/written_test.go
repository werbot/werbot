package mysqlconnector

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// TestLineOfAWrittenCommand: a command that the connection took to its last byte has a
// line, for the database can have run it; one that lacks a byte has none.
func TestLineOfAWrittenCommand(t *testing.T) {
	const cut = "SELECT 'cut'"
	for short, want := range map[int][]string{0: {"SELECT 1 ", cut + " " + dbproxy.NoReply}, 1: {"SELECT 1 "}} {
		conn := &connectortest.CutConn{Mark: cut, Short: short}
		g := serveGW(t, gwOpts{db: mysqltest.Options{Rows: 1}, dial: conn.Dial})
		_, err := g.cli.Execute("SELECT 1")
		require.NoError(t, err)
		_, err = g.cli.Execute(cut)
		require.Error(t, err)
		require.Error(t, g.ended(t))
		var lines []string
		for _, e := range g.entries(t) {
			lines = append(lines, e.Text+" "+e.Error)
		}
		require.Equal(t, want, lines, "%d bytes short", short)
	}
}
