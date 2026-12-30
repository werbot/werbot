package app

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/sqlclass/pg"
)

// silentPostgres logs everyone in and answers no query; full is closed after
// the n-th.
func silentPostgres(t *testing.T, n int) (addr string, full chan struct{}) {
	t.Helper()
	got, full := 0, make(chan struct{})
	return fakePostgres(t, func(*pgproto3.Backend) {
		if got++; got == n {
			close(full)
		}
	}), full
}

// quickPostgres answers every query at once, without rows.
func quickPostgres(t *testing.T) string {
	t.Helper()
	return fakePostgres(t, func(b *pgproto3.Backend) {
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
		b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		_ = b.Flush()
	})
}

// fakePostgres logs everyone in and calls query for each query it gets.
func fakePostgres(t *testing.T, query func(b *pgproto3.Backend)) (addr string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	serve := func(nc net.Conn) {
		defer nc.Close() //nolint:errcheck // test server
		b := pgproto3.NewBackend(nc, nc)
		if _, err := b.ReceiveStartupMessage(); err != nil {
			return
		}
		b.Send(&pgproto3.AuthenticationOk{})
		b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		if b.Flush() != nil {
			return
		}
		for {
			msg, err := b.Receive()
			if err != nil {
				return
			}
			if _, ok := msg.(*pgproto3.Query); ok {
				query(b)
			}
		}
	}
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(nc)
		}
	}()
	return ln.Addr().String()
}

// pgFrontend is a client logged in to db of the resource pg through SSH.
func (s *stack) pgFrontend(t *testing.T, port uint32, db string) *pgproto3.Frontend {
	t.Helper()
	nc := s.connect(t, fmt.Sprintf("pg:%d", port))
	f := pgproto3.NewFrontend(nc, nc)
	f.Send(&pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersion30, Parameters: map[string]string{"user": "alice", "database": db}})
	require.NoError(t, f.Flush())
	for ready := false; !ready; {
		msg, err := f.Receive()
		require.NoError(t, err)
		_, ready = msg.(*pgproto3.ReadyForQuery)
	}
	return f
}

// What a query log line costs beside its text, with the database app
// (pgconnector's lineRest), and how much of all lines may wait (its maxWaiting).
const (
	lineCost = 200 + len("app")
	mayWait  = 8 << 20
)

// longTexts is as many different statements as a session may have waiting for
// their replies, by the length of their lines in the query log: a few as long
// as a line keeps, the others short.
func longTexts() []string {
	const (
		short = lineCost + len("select 12345")
		longs = 16
	)
	texts := make([]string, longs+(mayWait-longs*(lineCost+64<<10))/short)
	for i := range texts {
		texts[i] = fmt.Sprintf("select %d", i)
		if every := len(texts) / longs; i%every == 0 && i/every < longs {
			texts[i] += " /*" + strings.Repeat("v", 64<<10-short) + "*/"
		}
	}
	return texts
}

// pastTheBound is a statement for which longTexts and costlyTexts leave no room.
var pastTheBound = "select 'past the bound' /*" + strings.Repeat("v", 64<<10) + "*/"

// sumText is statement i as a sum of about size bytes: the classifier needs
// far longer for it than for other texts of that length. run is of the test's
// run: no class cache knows the text from an earlier one.
func sumText(i int, run int64, size int) string {
	s := fmt.Sprintf("select %d, %d", run, i)
	return s + strings.Repeat("+1", (size-len(s))/2)
}

// costlyTexts is as many statements as may wait, the first of them costly to
// classify: over 3 s of work.
func costlyTexts() (texts []string) {
	run := time.Now().UnixNano()
	for left := mayWait; ; {
		text := fmt.Sprintf("select %d", len(texts))
		if len(texts) < 100 {
			text = sumText(len(texts), run, 3000)
		}
		if left -= lineCost + len(text); left < 0 {
			return texts
		}
		texts = append(texts, text)
	}
}

// drainedLines stops a gateway while a session with the database at addr has
// sent texts, once ready returns, and returns the lines of the session at the
// server. extra goes behind texts. The end must be written within 5 s: the
// gateway waits 10, and a loaded host is slower. The race detector makes the
// many lines about four times slower, so the time counts only without it.
func drainedLines(t *testing.T, addr string, texts []string, extra string, ready func(f *pgproto3.Frontend)) []querylogLine {
	t.Helper()
	require.NoError(t, pg.Warmup()) // else nothing is classified
	s, hc := startStackEnv(t, nil)
	host, port := hostPort(t, addr)
	const secret = "werbot-pg-drain-secret-90b3" //nolint:gosec // the test resource password
	res := s.createResource(t, s.gatewayID, "pg", "postgres", &postgresv1.Config{Host: host, Port: port,
		Database: "app", Username: "app", Sslmode: "disable"}, secret, true)
	s.resourceReady(t, "pg")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s.gwSSH = ln.Addr().String()
	cfg := gateway.Config{ServerURL: s.url, JoinToken: s.token, DataDir: t.TempDir(), Name: "gw-drain",
		IdleTimeout: time.Minute, DrainTimeout: time.Millisecond, MaxSessions: 10}
	logs := &syncBuffer{}
	run := func(ln net.Listener) (stop context.CancelFunc, stopped chan struct{}) {
		stopped = make(chan struct{})
		require.NoError(t, runUntilUp(t, func(ctx context.Context, reg *metrics.Registry) error {
			defer close(stopped)
			ctx, stop = context.WithCancel(ctx) //nolint:gosec // the caller stops it, or the test's end
			c := cfg
			c.Metrics = reg
			return gateway.Serve(ctx, c, ln, slog.New(slog.NewTextHandler(logs, nil)))
		}))
		return stop, stopped
	}
	stop, stopped := run(ln)

	f := s.pgFrontend(t, port, "app")
	go func() {
		for i, text := range append(texts[:len(texts):len(texts)], extra) {
			f.Send(&pgproto3.Query{String: text})
			if i%500 == 0 {
				_ = f.Flush()
			}
		}
		_ = f.Flush()
	}()
	ready(f)

	start := time.Now()
	stop()
	require.Eventually(t, func() bool { // the last thing a session writes
		ends, _ := filepath.Glob(filepath.Join(cfg.DataDir, "spool", "*", "end.json"))
		return len(ends) == 1
	}, 20*time.Second, 5*time.Millisecond)
	took := time.Since(start)
	t.Logf("the session ended after %v", took.Round(time.Millisecond))
	if !raceEnabled {
		assert.Less(t, took, 5*time.Second, "the gateway waits 10s")
	}
	<-stopped
	require.NotContains(t, logs.String(), "sessions did not end after cancel")

	ln, err = net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	run(ln) // sends what the first one could not any more
	sid := endedSession(t, s, res)
	assert.Equal(t, "gateway_shutdown", s.endReason(t, sid))
	return s.querylog(t, hc, sid, secret)
}

// endReason is why session sid ended.
func (s *stack) endReason(t *testing.T, sid uuid.UUID) (reason string) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(context.Background(), "SELECT end_reason FROM session WHERE id = $1", sid).Scan(&reason))
	return reason
}

// requireTexts fails unless lines are those of texts, in order and whole,
// each with the error want.
func requireTexts(t *testing.T, texts []string, lines []querylogLine, want string) {
	t.Helper()
	require.Len(t, lines, len(texts))
	for i, l := range lines {
		require.Equal(t, [2]string{"allow", want}, [2]string{l.Decision, l.Error})
		if l.SQL != texts[i] { // not Equal: it would print the texts
			t.Fatalf("line %d has another text", i)
		}
	}
}

var unclassified = []string{"opaque", "unclassified"}

// A gateway that stops while as many different statements as a session may
// have wait for their replies, and one more for room: the end of the session
// and a line for each of the former reach the server, verified.
func TestPostgresDrainFullQueue(t *testing.T) {
	for name, texts := range map[string][]string{"long texts": longTexts(), "costly texts": costlyTexts()} {
		t.Run(name, func(t *testing.T) {
			addr, full := silentPostgres(t, len(texts))
			lines := drainedLines(t, addr, texts, pastTheBound, func(*pgproto3.Frontend) { <-full })
			requireTexts(t, texts, lines, "no reply")
			assert.Equal(t, []string{"read"}, lines[0].Classes)
			if name == "costly texts" {
				assert.Equal(t, unclassified, lines[99].Classes)
			}
		})
	}
}

// A gateway that stops right after the replies to many statements: each has
// its line, though the log is far behind.
func TestPostgresDrainAnswered(t *testing.T) {
	run := time.Now().UnixNano()
	for name, text := range map[string]func(i int) string{
		"costly texts": func(i int) string { return sumText(i, run, 1000) },
		"long texts":   func(i int) string { return fmt.Sprintf("select %d /*%s*/", i, strings.Repeat("v", 60000)) },
	} {
		t.Run(name, func(t *testing.T) {
			texts := make([]string, 1100)
			for i := range texts {
				texts[i] = text(i)
			}
			lines := drainedLines(t, quickPostgres(t), texts[:len(texts)-1], texts[len(texts)-1], func(f *pgproto3.Frontend) {
				for got := 0; got < len(texts); {
					msg, err := f.Receive()
					require.NoError(t, err)
					if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
						got++
					}
				}
			})
			requireTexts(t, texts, lines, "")
		})
	}
}
