package gateway

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// goneTarget takes nothing, and fails once the target is gone.
type goneTarget struct{ gone chan struct{} }

func (g goneTarget) Write([]byte) (int, error) { <-g.gone; return 0, errors.New("the target is gone") }

// A client sends on while its target is gone. What the session drops (Input.Lost) leaves
// the window budget, though nobody relays it: the charge of the connection goes back to
// what an idle one costs, and the client is never held up.
func TestLostInputLeavesTheBudget(t *testing.T) {
	const idle = 64 << 10
	b := newTestBudget(1 << 40) // no eviction helps
	e := holdSSH(t, b)
	stop := make(chan struct{})
	defer close(stop)
	go b.run(stop) // the sweeper settles the framing of the dropped input, as the other window tests run it
	target, over := goneTarget{make(chan struct{})}, make(chan struct{})
	swapConnector(t, funcConn{typ: "flood", kinds: []Kind{KindStream}, serve: func(ctx context.Context, s *Session) error {
		in := NewInput(target)
		_, _ = CopyBuffer(in, s.Stream)
		if in.Lost(s.Stream) == nil {
			return errors.New("the input ended well")
		}
		select { // the output runs to its own end
		case <-over:
		case <-ctx.Done():
		}
		return nil
	}})
	c := e.client(t, "alice+flood")
	ch, reqs, err := c.OpenChannel("direct-tcpip", gossh.Marshal(fwdOpen{"10.0.0.5", 1, "127.0.0.1", 1}))
	require.NoError(t, err)
	go gossh.DiscardRequests(reqs)
	cw := theConn(t, b)
	// Wait until the channel's baseline is in place (startBaseline runs in newWindowChannel just
	// before it registers with the budget) before the client sends, so every written byte falls
	// after the baseline and is charged. The underlying open-gap — a client that sends in the few
	// microseconds between the open confirmation and startBaseline is under-charged for that one
	// window — is tiny and belongs to after-the-release work.
	require.Eventually(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return len(b.conns[cw].channels) == 1
	}, 5*time.Second, time.Millisecond, "the channel is registered: its baseline is in place")
	_, err = ch.Write(make([]byte, windowChannelWindowSize)) // all the client may send
	require.NoError(t, err)
	require.Eventually(t, func() bool { return b.total() > windowChannelWindowSize }, 5*time.Second, time.Millisecond, "positive control: unread input is charged")

	close(target.gone)
	sent := make(chan error, 1)
	go func() { _, err := io.CopyN(ch, zeros{}, 16*windowChannelWindowSize); sent <- err }()
	select {
	case err := <-sent:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("the client waits for the window")
	}
	require.Eventually(t, func() bool { return b.total() <= idle }, 5*time.Second, time.Millisecond, "the dropped input stays charged")
	require.Equal(t, 1, e.p.active.used(), "the session goes on")
	require.EqualValues(t, 1, cw.chans.Load())

	close(over)
	require.Eventually(t, func() bool { return cw.chans.Load() == 0 && e.p.active.used() == 0 }, 5*time.Second, time.Millisecond, "the drop ends with the session")
	require.NoError(t, c.Close())
	require.Eventually(t, func() bool { return b.total() == 0 }, 5*time.Second, time.Millisecond)
}
