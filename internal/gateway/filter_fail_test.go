package gateway

import (
	"bufio"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runFiltered opens a stream of resource on filterq and runs it on a pipe:
// the client end, and a channel closed once Run returned and the front
// closed the stream.
func (e *pipeEnv) runFiltered(t *testing.T, resource string) (*Session, net.Conn, <-chan struct{}) {
	t.Helper()
	s, err := e.p.Open(t.Context(), e.streamReq(resource))
	require.NoError(t, err)
	client, server := net.Pipe()
	s.Stream = server
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = e.p.Run(t.Context(), s, filterConn{})
		_ = server.Close() // as a front does after Run
	}()
	t.Cleanup(func() { _ = client.Close(); <-done })
	return s, client, done
}

// lineTrip writes line to client and reads the answer line.
func lineTrip(t *testing.T, client net.Conn, line string) string {
	t.Helper()
	_, err := io.WriteString(client, line)
	require.NoError(t, err)
	got, err := bufio.NewReader(client).ReadString('\n')
	require.NoError(t, err)
	return got
}

// TestFilterFailureEndsSession: a filter that fails in the middle of a
// session ends it pii_filter_failed within a second; the client gets no
// byte after the failure, the filter is not asked again, the failure is
// counted once and other sessions live on.
func TestFilterFailureEndsSession(t *testing.T) {
	spy := &filterSpy{}
	filters := spy.tags()
	e := newFilterEnv(t, spy)
	s, client, done := e.runFiltered(t, "fq")
	_, other, _ := e.runFiltered(t, "fq")
	assert.Equal(t, "ax\n", lineTrip(t, client, "a\n"), "positive control: filtered")

	f := (*filters)[0]
	f.panics.Store(true)
	start := time.Now()
	_, err := io.WriteString(client, "b "+testPAN+"\n")
	require.NoError(t, err)
	rest, _ := io.ReadAll(client)
	<-done
	assert.Less(t, time.Since(start), time.Second)
	assert.Empty(t, rest, "no byte after the failure")
	assert.Equal(t, EndReasonFilterFailed, e.onlyEnd(t).reason)

	calls := f.calls.Load()
	_, err = s.filter.Cell("c", []byte("v"))
	require.ErrorIs(t, err, ErrFilterFailed)
	_, err = s.filter.JSON([]byte("{}"))
	require.ErrorIs(t, err, ErrFilterFailed)
	assert.Equal(t, calls, f.calls.Load())
	assert.Contains(t, e.metrics(t), "werbot_gateway_filter_failures_total 1")
	assert.NotContains(t, e.log.String(), testPAN, "the log holds no module text")

	assert.Equal(t, "cx\n", lineTrip(t, other, "c\n"), "the other session lives on")
}
