package mysqlconnector

import (
	"bufio"
	"encoding/binary"
	"sync/atomic"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// toggled is a session whose PDP denies every operation while deny is set.
func toggled(t *testing.T) (*gw, *atomic.Bool) {
	t.Helper()
	deny := &atomic.Bool{}
	pdp := &connectortest.PDP{TextDependent: true, Rule: func(gateway.AccessRequest) gateway.Decision {
		return gateway.Decision{Allow: !deny.Load(), Message: "off"}
	}}
	return serveGW(t, gwOpts{hooks: gateway.SessionHooks{PDP: pdp}}), deny
}

// prepareOne prepares "DO ?" with a raw COM_STMT_PREPARE: PREPARE_OK, one
// parameter definition and its EOF.
func prepareOne(t *testing.T, g *gw) uint32 {
	t.Helper()
	p := g.cmd(t, append([]byte{mysql.COM_STMT_PREPARE}, "DO ?"...)...)
	require.Equal(t, mysql.OK_HEADER, p[0])
	g.reply(t)
	g.reply(t)
	return binary.LittleEndian.Uint32(p[1:5])
}

// executeOne is a COM_STMT_EXECUTE of id with one parameter: types (nil
// binds none: the database's last types hold) and the value bytes.
func executeOne(id uint32, types, value []byte) []byte {
	p := append(executeCmd(id), 0) // NULL bitmap
	if types == nil {
		p = append(p, 0)
	} else {
		p = append(append(p, 1), types...)
	}
	return append(p, value...)
}

// executeParams are the parameters of the allowed executes the querylog shows.
func executeParams(t *testing.T, g *gw) [][]string {
	t.Helper()
	var out [][]string
	for _, e := range g.entries(t) {
		if e.Kind == "execute" && e.Decision == "allow" {
			out = append(out, e.Params)
		}
	}
	return out
}

func TestDeniedExecuteKeepsLongData(t *testing.T) {
	g, deny := toggled(t)
	id := prepareOne(t, g)
	w := bufio.NewWriter(g.raw)
	require.NoError(t, writePacket(w, 0, append(append(append([]byte{mysql.COM_STMT_SEND_LONG_DATA}, le32(id)...), 0, 0), "x"...)))
	require.NoError(t, w.Flush())
	str := []byte{mysql.MYSQL_TYPE_VAR_STRING, 0}
	deny.Store(true)
	require.Equal(t, deniedErr("werbot: query denied: off"), errOf(t, g.cmd(t, executeOne(id, str, nil)...)))
	deny.Store(false)
	// the fake database cannot bind long data (go-mysql's server answers
	// ERR 1105): the execute reached it, the querylog shows what it binds
	require.Equal(t, uint16(mysql.ER_UNKNOWN_ERROR), errOf(t, g.cmd(t, executeOne(id, str, nil)...)).Code)
	require.Equal(t, [][]string{{"<long data>"}}, executeParams(t, g),
		"the database still holds the long data a denied execute never sent")
}

func TestDeniedExecuteKeepsTypes(t *testing.T) {
	g, deny := toggled(t)
	id := prepareOne(t, g)
	long := []byte{mysql.MYSQL_TYPE_LONGLONG, 0}
	require.Equal(t, mysql.OK_HEADER, g.cmd(t, executeOne(id, long, binary.LittleEndian.AppendUint64(nil, 5))...)[0])
	deny.Store(true)
	require.Equal(t, deniedErr("werbot: query denied: off"),
		errOf(t, g.cmd(t, executeOne(id, []byte{mysql.MYSQL_TYPE_VAR_STRING, 0}, []byte{2, 'a', 'b'})...)))
	deny.Store(false)
	require.Equal(t, mysql.OK_HEADER, g.cmd(t, executeOne(id, nil, binary.LittleEndian.AppendUint64(nil, 6))...)[0])
	require.Equal(t, [][]string{{"5"}, {"6"}}, executeParams(t, g),
		"the types a denied execute bound never reached the database")
}
