package gateway

import (
	"bytes"
	"context"
	"io"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// readersSSH is a front on b whose command "read" reads its input and "lost" drops it, because
// its target takes nothing; "wait" does nothing.
func readersSSH(t *testing.T, b *windowBudget) *sshEnv {
	t.Helper()
	cfg := Config{MaxSessions: 10}
	withConnector(t, funcConn{typ: "flood", kinds: []Kind{KindExec, KindStream}, serve: func(ctx context.Context, s *Session) error {
		switch s.Exec.Command {
		case "read":
			go func() { _, _ = io.Copy(io.Discard, s.Exec.Stdin) }()
		case "lost":
			target := goneTarget{make(chan struct{})}
			close(target.gone)
			in := NewInput(target)
			_, _ = CopyBuffer(in, s.Exec.Stdin)
			_ = in.Lost(s.Exec.Stdin)
		}
		<-ctx.Done()
		return nil
	}})
	e := newSSHEnv(t, cfg)
	e.m["rflood"] = uuid.New()
	e.f.setPolicy(compileTest(t, e.m, sshPolicies, nil, res{"rflood", "flood", "flood"}))
	return e.serveBudget(t, cfg, stuckGraceTest, b)
}

// A session still reads a channel that is shed, so its discard is a second reader. At the end
// of the connection both end, and nothing keeps the input of the connection. So it is with
// Input.Lost, which reads for a session whose target is gone.
func TestReadersOfShedChannelEnd(t *testing.T) {
	for _, reader := range []string{"read", "lost"} {
		t.Run(reader, func(t *testing.T) { readersEnd(t, reader) })
	}
}

func readersEnd(t *testing.T, reader string) {
	b := newTestBudget(1 << 40)
	e := readersSSH(t, b)
	heap := sshWindowHeap()
	const input = 2 * windowChannelWindowSize
	func() { // so that nothing here keeps the connection
		c, _ := e.deafClient(t)
		var ins []io.Writer
		for _, cmd := range []string{reader, reader, reader, "wait", "wait"} {
			s, err := c.NewSession()
			require.NoError(t, err)
			in, err := s.StdinPipe()
			require.NoError(t, err)
			require.NoError(t, s.Start(cmd))
			ins = append(ins, in)
			if cmd == "lost" { // the write that fails
				_, err = in.Write([]byte("x"))
				require.NoError(t, err)
			}
		}
		for _, in := range ins[3:] {
			_, err := in.Write(make([]byte, windowChannelWindowSize))
			require.NoError(t, err)
		}
		var read []*windowChannel
		cw := theConn(t, b)
		require.Eventually(t, func() bool {
			read = nil
			b.mu.Lock()
			defer b.mu.Unlock()
			for ch := range b.conns[cw].channels {
				if ch.inRead.Load() {
					read = append(read, ch)
				}
			}
			return len(read) == 3 && cw.wireIn.Load() > input
		}, 5*time.Second, time.Millisecond, "the sessions read")
		require.Greater(t, sshWindowHeap()-heap, int64(input), "positive control: the input is held")
		for _, ch := range read {
			ch.evictDrain(windowDrainGrace)
		}
		for _, in := range ins[:3] {
			go func() { _, _ = in.Write(make([]byte, windowChannelWindowSize)) }()
		}
		time.Sleep(time.Millisecond)
		require.NoError(t, c.Close())
	}()
	stacks := make([]byte, 4<<20)
	assert.Eventually(t, func() bool {
		return !bytes.Contains(stacks[:runtime.Stack(stacks, true)], []byte("gateway.(*windowChannel).take"))
	}, 5*time.Second, 20*time.Millisecond, "a reader waits for ever")
	assert.Eventually(t, func() bool { return sshWindowHeap()-heap < input/4 }, 5*time.Second, 20*time.Millisecond, "the input is still held")
}

// askedChannel is a channel that tells how many reads are in it.
type askedChannel struct {
	gossh.Channel
	reads chan struct{} // one value for each
	data  chan int      // the size of what the next read gets; closed: the end
}

func (c askedChannel) Close() error { return nil }
func (c askedChannel) Read([]byte) (int, error) {
	c.reads <- struct{}{}
	n, ok := <-c.data
	<-c.reads
	if !ok {
		return 0, io.EOF
	}
	return n, nil
}

// Of two readers one waits in the library. The channel counts as read until that one returns.
func TestOneReaderAtATime(t *testing.T) {
	cw := &connWindow{}
	in := askedChannel{reads: make(chan struct{}, 2), data: make(chan int)}
	ch := newWindowChannel(quietChannel{in}, cw, nil, uuid.Nil)
	got := make(chan int, 2)
	for range 2 {
		go func() { n, _ := ch.Read(make([]byte, 10)); got <- n }()
	}
	time.Sleep(50 * time.Millisecond)
	assert.Len(t, in.reads, 1)
	in.data <- 10
	assert.Equal(t, 10, <-got)
	require.Eventually(t, func() bool { return len(in.reads) == 1 }, 5*time.Second, time.Millisecond, "the other one reads now")
	assert.True(t, ch.inRead.Load(), "it waits, so the channel is empty")
	in.data <- 5
	assert.Equal(t, 5, <-got)
	assert.False(t, ch.inRead.Load())
}

// A session that waits for input keeps the discard waiting for its turn. It waits only when
// there is no input, so the discard is over as if it waited itself.
func TestDiscardBehindReader(t *testing.T) {
	b := newTestBudget(1 << 40)
	in := askedChannel{reads: make(chan struct{}, 2), data: make(chan int)}
	ch := newWindowChannel(quietChannel{in}, &connWindow{}, b, uuid.Nil)
	go func() { _, _ = ch.Read(make([]byte, 10)) }()
	require.Eventually(t, ch.inRead.Load, 5*time.Second, time.Millisecond)
	ch.drainPerson, ch.drainBytes = uuid.New(), 1
	b.drainingBy[ch.drainPerson] = 1
	b.draining.Store(1)
	ch.evictDrain(windowDrainGrace)
	assert.Eventually(t, func() bool { return b.draining.Load() == 0 }, windowDrainGrace/2, time.Millisecond)
	assert.True(t, ch.inRead.Load(), "the session still waits")
	close(in.data)
}

// What a connection sent before a channel opened, and what was read of it, does not lower the
// charge of the channel.
func TestWindowKeepsChargeAfterReads(t *testing.T) {
	cw := &connWindow{}
	cw.wireIn.Store(100 << 20)
	cw.payloadRead.Store(100 << 20)
	ch := newWindowChannel(nil, cw, nil, uuid.Nil)
	cw.wireIn.Add(1 << 20)
	assert.EqualValues(t, 1<<20*windowKNum/windowKDen, ch.occupancy())
}
