package mongoconnector

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

// TestLineOfAWrittenCommand: a command that the connection took to its last byte has a
// line, for the database can have run it; one that lacks a byte has none.
func TestLineOfAWrittenCommand(t *testing.T) {
	for short, want := range map[int][]string{0: {"", dbproxy.NoReply}, 1: {""}} {
		conn := &connectortest.CutConn{Mark: "cut", Short: short}
		g := listenGW(t, gwOpts{db: startDB(t, mongotest.Options{}), dial: conn.Dial})
		nc := g.conn(t)
		okReply(t, run(t, nc, 1, bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "app"}}))
		_, err := mongotest.Command(nc, 2, bson.D{{Key: "ping", Value: 1}, {Key: "comment", Value: "cut"}, {Key: "$db", Value: "app"}})
		require.Error(t, err)
		require.Error(t, g.serveErr(t))
		var errs []string
		for _, e := range g.entries() {
			errs = append(errs, e.Error)
		}
		require.Equal(t, want, errs, "%d bytes short", short)
	}
}
