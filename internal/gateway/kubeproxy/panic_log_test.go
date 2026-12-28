package kubeproxy_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway"
)

// logBuffer is a log that its writer and the test use at once.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *logBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// A panic while a request is served over a stream is an error in the log of the gateway,
// without the credential that the code at fault had in its hands.
func TestStreamPanicLogged(t *testing.T) {
	var log logBuffer
	e := newExecEnv(t, (*execEnv).overConnect, shell)
	e.mu.Lock()
	e.session.Log = slog.New(slog.NewTextHandler(&log, nil))
	token := string(e.session.Secret.Values()[0])
	e.mu.Unlock()
	e.kids.opening = func(context.Context, gateway.ChildRequest) error { panic("no child with " + token) }
	require.EqualError(t, e.at.stream(t, "SPDY", execPath, command("echo", "hi"), remotecommand.StreamOptions{Stdout: io.Discard}), "werbot: internal error")
	e.half().requireEnded(t, 5*time.Second)

	// the client has its answer before the line is written
	require.Eventually(t, func() bool { return strings.Contains(log.String(), "level=ERROR") }, 5*time.Second, 10*time.Millisecond)
	require.Contains(t, log.String(), "no child with [redacted]")
	requireNone(t, log.String(), "the log", token)
}
