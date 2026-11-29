package mysqlconnector

import (
	"bufio"
	"bytes"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// A masked session reads a cursor: the execute announces the columns, the
// fetch's rows (which carry no types) are masked with that statement's,
// whatever ran in between.
func TestMaskedCursorFetch(t *testing.T) {
	binRow := append([]byte{0, 0}, lenStr([]byte("s3cr3t"))...) // header, NULL bitmap, one string
	db := join(
		pkt(1, []byte{1}), pkt(2, colDef("c", mysql.MYSQL_TYPE_VAR_STRING)), pkt(3, eofPacket(mysql.SERVER_STATUS_CURSOR_EXISTS)),
		pkt(1, okPacket(0)), // statement 2: no result set
		pkt(1, binRow), pkt(2, eofPacket(mysql.SERVER_STATUS_LAST_ROW_SEND)))
	var out bytes.Buffer
	s := testSession()
	s.Recording = &connectortest.MemRecording{}
	h := gateway.SessionHooks{Mask: maskSecret}
	g := dbproxy.NewGuard(s, h, dbproxy.GuardConfig{Type: "mysql", Dialect: sqlDialect})
	defer g.Close()
	c := &session{s: s, cfg: &mysqlv1.Config{}, h: h, g: g, t0: time.Now(), cw: bufio.NewWriter(&out),
		db:    &dbSide{r: bufio.NewReader(bytes.NewReader(db)), w: bufio.NewWriter(io.Discard)},
		stmts: map[uint32]*stmt{1: {text: "SELECT c FROM t"}, 2: {text: "DO 1"}}}
	c.lim = newLimiter(h, func() {})
	require.NoError(t, c.execute(t.Context(), executeCmd(1)))
	require.NoError(t, c.execute(t.Context(), executeCmd(2)))
	require.NoError(t, c.fetch(t.Context(), append(append([]byte{mysql.COM_STMT_FETCH}, le32(1)...), le32(10)...)), "the session goes on")
	if strings.Contains(out.String(), "s3cr3t") {
		t.Fatal("the fetched row is not masked")
	}
	require.Contains(t, out.String(), "[masked]")
}
