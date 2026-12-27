package gateway_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/redcon"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// shedDatabase is a database that tells what ran, and a client that sends statements to it
// without a wait for the answers.
type shedDatabase struct {
	cfg    []byte
	addr   string
	login  func(conn net.Conn) error
	encode func(statement string) []byte
	ran    func() []string
}

// statement is the statement with number n: one that lost a part, or got one of another, is
// not equal to any.
func statement(n int) string {
	return fmt.Sprintf("insert into t values (%d, '%s')", n, strings.Repeat(strconv.Itoa(n%10), 30_000))
}

// TestShedChannelRunsWholeStatements: when the gateway takes the channel of a database away,
// the statements that came whole ran in their order, and no other text.
func TestShedChannelRunsWholeStatements(t *testing.T) {
	for typ, start := range map[string]func(t *testing.T) shedDatabase{"postgres": shedPostgres, "mysql": shedMySQL, "redis": shedRedis} {
		for range 3 {
			t.Run(typ, func(t *testing.T) { statementsStayWhole(t, typ, start(t)) })
		}
	}
}

func statementsStayWhole(t *testing.T, typ string, db shedDatabase) {
	f := gateway.NewShedFront(t, realConnectors[typ], db.cfg)
	conn, err := f.Client(t).Dial("tcp", db.addr)
	require.NoError(t, err)
	require.NoError(t, db.login(conn))
	go func() { _, _ = io.Copy(io.Discard, conn) }()
	broken := make(chan struct{})
	go func() {
		defer close(broken)
		for n := 0; err == nil; n++ {
			_, err = conn.Write(db.encode(statement(n)))
		}
	}()
	f.Shed(t, shedAfter)
	select {
	case <-broken:
	case <-time.After(10 * time.Second):
		t.Fatal("the client still sends")
	}
	requireReason(t, f, "input_overflow")
	ran := db.ran()
	require.NotEmpty(t, ran, "positive control")
	for n, s := range ran {
		if s != statement(n) {
			t.Fatalf("the text that ran as number %d is not the one that was sent", n)
		}
	}
}

// texts keeps the long statements that ran.
type texts struct {
	mu  sync.Mutex
	all []string
}

func (x *texts) add(s string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.all = append(x.all, s)
}

func (x *texts) get() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.all
}

func databaseConfig(t *testing.T, addr string, more map[string]any) []byte {
	host, port := splitAddr(t, addr)
	more["host"], more["port"], more["username"] = host, port, "app"
	return config(more)
}

func shedPostgres(t *testing.T) shedDatabase {
	ran := &texts{}
	addr := serveTCP(t, servePostgres(ran.add))
	return shedDatabase{addr: addr, ran: ran.get, cfg: databaseConfig(t, addr, map[string]any{"database": "main", "sslmode": "disable"}),
		login: func(conn net.Conn) error {
			fe := pgproto3.NewFrontend(conn, conn)
			fe.Send(postgresStart)
			if err := fe.Flush(); err != nil {
				return err
			}
			for {
				m, err := fe.Receive()
				if err != nil {
					return err
				}
				if _, ready := m.(*pgproto3.ReadyForQuery); ready {
					return nil
				}
			}
		},
		encode: func(s string) []byte { b, _ := (&pgproto3.Query{String: s}).Encode(nil); return b }}
}

func shedMySQL(t *testing.T) shedDatabase {
	db := mysqltest.Start(t, mysqltest.Options{User: "app", Password: gateway.ShedSecret})
	return shedDatabase{addr: db.Addr, cfg: databaseConfig(t, db.Addr, map[string]any{"tlsMode": "disable"}),
		login: func(conn net.Conn) error {
			_, err := client.ConnectWithDialer(context.Background(), "tcp", "gateway", "anyone", "", "",
				func(context.Context, string, string) (net.Conn, error) { return conn, nil })
			return err
		},
		encode: func(s string) []byte { // COM_QUERY
			size := binary.LittleEndian.AppendUint32(nil, uint32(len(s)+1)) //nolint:gosec // 3 bytes and the number 0
			return append(append(size, 3), s...)
		},
		ran: func() (long []string) { // not the questions of the gateway
			for _, q := range db.Queries() {
				if len(q) > 1000 {
					long = append(long, q)
				}
			}
			return long
		}}
}

func shedRedis(t *testing.T) shedDatabase {
	ran := &texts{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := redcon.NewServer("", func(c redcon.Conn, cmd redcon.Command) {
		if last := cmd.Args[len(cmd.Args)-1]; len(last) > 1000 {
			ran.add(string(last))
		}
		c.WriteString("OK")
	}, func(redcon.Conn) bool { return true }, nil)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	addr := ln.Addr().String()
	return shedDatabase{addr: addr, ran: ran.get, cfg: databaseConfig(t, addr, map[string]any{"tlsMode": "disable"}),
		login: func(net.Conn) error { return nil },
		encode: func(s string) []byte {
			return fmt.Appendf(nil, "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$%d\r\n%s\r\n", len(s), s)
		}}
}
