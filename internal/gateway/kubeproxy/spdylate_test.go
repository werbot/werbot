package kubeproxy_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
)

// lingering is a connection whose writes return later than they arrive, once slow is set.
type lingering struct {
	net.Conn
	slow atomic.Bool
}

func (l *lingering) Write(p []byte) (int, error) {
	n, err := l.Conn.Write(p)
	if l.slow.Load() {
		time.Sleep(30 * time.Millisecond)
	}
	return n, err
}

// A session may end in the moment its client got the answer for the last stream. To that
// client the command runs, and a connection that closes without a status would be code 0.
func TestSessionEndsWithLastStream(t *testing.T) {
	served := make(chan struct{})
	client, server := net.Pipe()
	slow := &lingering{Conn: server}
	e := newExecEnv(t, func(e *execEnv, t *testing.T, ctx context.Context) { //nolint:revive // t first, as in the other helpers
		s := e.streamSession(slow)
		go func() { defer close(served); _ = kubeproxy.New().Serve(ctx, s) }()
	}, shell)
	c := upgradeSPDY(t, &gate{Conn: client})
	status := openStream(t, c, "error")
	openStream(t, c, "stdin")
	slow.slow.Store(true)
	openStream(t, c, "stdout")
	e.end(reason("terminated"))
	got, err := io.ReadAll(status)
	require.NoError(t, err)
	var told struct{ Status, Message string }
	require.NoError(t, json.Unmarshal(got, &told), "%q", got)
	require.Equal(t, "Failure", told.Status)
	require.Equal(t, "werbot: session closed: terminated", told.Message)
	require.Empty(t, e.api.Requests(), "the cluster heard nothing")
	require.NoError(t, client.Close())
	<-served
}

// A client that opens every stream and takes no answer has the time to open them once more
// at most.
func TestSPDYAnswersNotTaken(t *testing.T) {
	opened := recordStreams(t)
	noNewGoroutines(t)
	kubeproxy.SetStreamTimes(t, 0, 0, 200*time.Millisecond)
	client, server := net.Pipe() // without a buffer: each write waits for its reader
	defer client.Close()         //nolint:errcheck // closed already
	served := make(chan struct{})
	newExecEnv(t, func(e *execEnv, t *testing.T, ctx context.Context) { //nolint:revive // t first, as in the other helpers
		s := e.streamSession(server)
		go func() { defer close(served); _ = kubeproxy.New().Serve(ctx, s) }()
	}, shell)
	go client.Write(opened)                                           //nolint:errcheck // the gateway closes it
	_, err := http.ReadResponse(bufio.NewReaderSize(client, 16), nil) //nolint:bodyclose // the connection goes on
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond) // it has all streams
	select {
	case <-served:
	case <-time.After(3 * time.Second):
		t.Fatal("the request goes on")
	}
}
