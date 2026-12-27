package pgconnector

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
)

// What waiting Parse and Bind messages keep for a line of theirs has a bound
// of its own: they get none unless they fail.
func TestWaitingKeptLimit(t *testing.T) {
	big := strings.Repeat("v", 60<<10)
	for name, each := range map[string]pgproto3.FrontendMessage{
		"texts":      &pgproto3.Parse{Query: big},
		"names":      &pgproto3.Close{ObjectType: 'S', Name: big}, // it keeps nothing
		"parameters": &pgproto3.Bind{Parameters: [][]byte{[]byte(big)}},
	} {
		t.Run(name, func(t *testing.T) {
			shortRoomTick(t, 100*time.Millisecond)
			db := newFakeDB(t, nil, func(b *pgproto3.Backend, _ net.Conn, _ *pgproto3.StartupMessage) {
				if fakeLogin(b) {
					fakeLoop(b, func(msg pgproto3.FrontendMessage) {
						if _, ok := msg.(*pgproto3.Sync); ok {
							b.Send(&pgproto3.NoticeResponse{Severity: "NOTICE", Code: "00000", Message: "all came"})
							_ = b.Flush()
						}
					})
				}
			})
			record := true
			cfg := &postgresv1.Config{Host: "127.0.0.1", Port: db.port, Database: "main", Username: "app", Sslmode: "disable", RecordParams: &record}
			p := serveProxy(t.Context(), t, testResource(t, cfg), passwordSecret(marker))
			conn, f := rawClient(t, p)
			require.NoError(t, conn.SetDeadline(time.Now().Add(20*time.Second)))
			fits := maxKept / len(big)
			for range fits {
				f.Send(each)
			}
			f.Send(&pgproto3.Sync{})
			require.NoError(t, f.Flush())
			msg, err := f.Receive()
			require.NoError(t, err)
			require.Equal(t, "all came", msg.(*pgproto3.NoticeResponse).Message)
			send(t, f, each)
			if name != "names" {
				require.Empty(t, requireLimit(t, p, f, errKept))
				return
			}
			require.NoError(t, conn.Close())
			require.Empty(t, p.entries(t))
		})
	}
}

// A real database gives the bytes of Parse messages back while they come,
// though it would keep their replies until the Sync.
func TestWaitingKeptGivenBack(t *testing.T) {
	cfg, secret := realPG(t)
	p := serveProxy(t.Context(), t, testResource(t, cfg), secret)
	conn, f := rawLogin(t, p, cfg.GetDatabase())
	require.NoError(t, conn.SetDeadline(time.Now().Add(30*time.Second)))
	for i := range 3 * maxKept / (60 << 10) {
		f.Send(&pgproto3.Parse{Query: valuesText(i)})
	}
	send(t, f, &pgproto3.Sync{})
	require.Zero(t, untilReady(t, f)["C"])
	require.NoError(t, conn.Close())
	require.Empty(t, p.entries(t))
}
