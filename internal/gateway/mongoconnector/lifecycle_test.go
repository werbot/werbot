package mongoconnector

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

// syncBuffer is a log sink safe for the session's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) has(text string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return bytes.Contains(s.b.Bytes(), []byte(text))
}

// captureLog sends slog to a buffer until the test ends.
func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf, prev := &syncBuffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// TestDatabaseClosedIdle: a command sent to a database that closed the connection
// has a line with an error, not one that reads as a success.
func TestDatabaseClosedIdle(t *testing.T) {
	db := startDB(t, mongotest.Options{})
	g := listenGW(t, gwOpts{db: db})
	nc := g.conn(t)
	ping := bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "app"}}
	okReply(t, run(t, nc, 1, ping))
	db.CloseConns()
	_, err := mongotest.Command(nc, 2, ping)
	require.Error(t, err)
	require.Error(t, g.serveErr(t))
	es := g.entries()
	require.Len(t, es, 2)
	require.Empty(t, es[0].Error, "positive control")
	require.Equal(t, dbproxy.NoReply, es[1].Error)
}

func TestConnectorLifecycle(t *testing.T) {
	logs := captureLog(t)
	db := startDB(t, mongotest.Options{})
	raw, err := protojson.Marshal(configOf(t, db))
	require.NoError(t, err)
	base := runtime.NumGoroutine()
	srv, cli := net.Pipe()
	rec := &connectortest.MemRecording{}
	s := &gateway.Session{Resource: gateway.Resource{Name: "docs", Type: "mongodb", Config: raw}, Secret: passwordSecret(marker),
		Dial: tcpDial, Stream: srv, Recording: rec}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Connector{}.Serve(ctx, s) }()
	okReply(t, run(t, cli, 1, bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "app"}}))
	require.Eventually(t, func() bool { return len(rec.Entries()) == 1 }, 2*time.Second, 10*time.Millisecond, "Recording.Event gets the command line")

	t0 := time.Now()
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err, "a cancel is not an error")
	case <-time.After(time.Second):
		t.Fatal("Serve outlives its context by a second")
	}
	require.Less(t, time.Since(t0), time.Second)
	_ = cli.Close()
	for deadline := time.Now().Add(2 * time.Second); runtime.NumGoroutine() > base && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	require.LessOrEqual(t, runtime.NumGoroutine(), base, "goroutines are left after the session")
	if logs.has(marker) {
		t.Fatal("the credential reached slog")
	}
}
