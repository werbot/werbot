package gateway

import (
	"io"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// A session that waits for input when its channel is shed gets none of what comes then: the
// discard may take what is behind it. Nor does it ever see the end of the input.
func TestWaitingReadOfShedChannel(t *testing.T) {
	in := askedChannel{reads: make(chan struct{}, 2), data: make(chan int)}
	ch := newWindowChannel(quietChannel{in}, &connWindow{}, newTestBudget(1<<40), uuid.Nil)
	var ended error
	client := newSSHClient()
	client.end = func(cause error) { ended = cause }
	ch.client.Store(client)
	type result struct {
		n   int
		err error
	}
	got := make(chan result, 1)
	read := func() { n, err := ch.Read(make([]byte, 10)); got <- result{n, err} }
	go read()
	in.data <- 10
	require.Equal(t, result{10, nil}, <-got, "positive control")

	go read()
	require.Eventually(t, ch.inRead.Load, 5*time.Second, time.Millisecond, "the session waits")
	ch.evictDrain(windowDrainGrace)
	require.Equal(t, causeOverflow, ended)
	in.data <- 10
	require.Equal(t, result{0, causeOverflow}, <-got)
	for range 2 {
		select {
		case in.data <- 10:
		case <-time.After(5 * time.Second):
			t.Fatal("the discard does not read on")
		}
	}
	close(in.data)
	for range 2 {
		n, err := ch.Read(make([]byte, 10))
		require.Zero(t, n)
		require.NotErrorIs(t, err, io.EOF)
		require.ErrorIs(t, err, causeOverflow)
	}
}

// The end of a session that reads before the pass told it has the same reason.
func TestReadOfShedChannelEndsSession(t *testing.T) {
	in := askedChannel{reads: make(chan struct{}, 1), data: make(chan int)}
	ch := newWindowChannel(quietChannel{in}, &connWindow{}, nil, uuid.Nil)
	var ended error
	client := newSSHClient()
	client.end = func(cause error) { ended = cause }
	ch.client.Store(client)
	ch.shed.Store(true)
	close(in.data)
	_, err := ch.Read(make([]byte, 10))
	require.ErrorIs(t, err, causeOverflow)
	require.Equal(t, causeOverflow, ended)
}
