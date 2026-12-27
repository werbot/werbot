package gateway

import (
	"bytes"
	"io"
	"net"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// freeChannel is a channel whose client takes everything.
type freeChannel struct{ gossh.Channel }

func (freeChannel) Write(p []byte) (int, error) { return len(p), nil }
func (freeChannel) CloseWrite() error           { return nil }

// emptySocket is far less than the window of a channel: the output waits for the socket.
const emptySocket = 64 << 10

// emptyPair is a connection in a budget of its own with n channels, and its client. rekey: the
// gateway asks for a key exchange after so many bytes; 0: the default of the library.
type emptyPair struct {
	b      *windowBudget
	cw     *connWindow
	chans  []*windowChannel
	client []gossh.Channel
	conn   *gossh.Client
	deaf   *deafConn
}

func newEmptyPair(t *testing.T, n int, rekey uint64) *emptyPair {
	t.Helper()
	return newEmptyPairIn(t, newTestBudget(1<<40), n, rekey)
}

func newEmptyPairIn(t *testing.T, b *windowBudget, n int, rekey uint64) *emptyPair {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close() //nolint:errcheck // a test listener
	p := &emptyPair{b: b}
	p.cw = &connWindow{budget: p.b}
	host, accepted, person := newKey(t), make(chan *windowChannel), uuid.New()
	go func() {
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		_ = nc.(*net.TCPConn).SetWriteBuffer(emptySocket)
		p.cw.conn = nc
		sc := &gossh.ServerConfig{NoClientAuth: true, Config: gossh.Config{RekeyThreshold: rekey}}
		sc.AddHostKey(host)
		_, chans, reqs, err := gossh.NewServerConn(windowConn{Conn: nc, cw: p.cw}, sc)
		if err != nil {
			return
		}
		go gossh.DiscardRequests(reqs)
		for nc := range chans {
			ch, reqs, err := nc.Accept()
			if err != nil {
				return
			}
			go gossh.DiscardRequests(reqs)
			p.cw.chans.Add(1)
			accepted <- newWindowChannel(ch, p.cw, p.b, person)
		}
	}()
	nc, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	require.NoError(t, nc.(*net.TCPConn).SetReadBuffer(emptySocket))
	p.deaf = &deafConn{Conn: nc, awake: make(chan struct{}), gone: make(chan struct{})}
	conn, chans, reqs, err := gossh.NewClientConn(p.deaf, "", &gossh.ClientConfig{HostKeyCallback: gossh.FixedHostKey(host.PublicKey())})
	require.NoError(t, err)
	p.conn = gossh.NewClient(conn, chans, reqs)
	t.Cleanup(func() { _ = p.conn.Close() })
	for range n {
		ch, reqs, err := p.conn.OpenChannel("session", nil)
		require.NoError(t, err)
		go gossh.DiscardRequests(reqs)
		p.client = append(p.client, ch)
		p.chans = append(p.chans, <-accepted)
	}
	return p
}

// still makes the client take nothing any more, while the gateway sends it output on the
// first channel without an end.
func (p *emptyPair) still() {
	p.deaf.deaf.Store(true)
	go func() {
		block := make([]byte, windowMaxPacketPayload)
		for {
			if _, err := p.chans[0].Write(block); err != nil {
				return
			}
		}
	}()
}

// standing waits until the output waits and is what was sent until then.
func (p *emptyPair) standing(t *testing.T) int64 {
	t.Helper()
	var last int64
	require.Eventually(t, func() bool {
		n := p.cw.written.Load()
		same := n > emptySocket && n == last
		last = n
		return same
	}, 10*time.Second, 300*time.Millisecond)
	return last
}

// tick is a tick of the sweeper after which every question that can be answered is.
func (p *emptyPair) tick() {
	p.b.sweep(time.Now())
	time.Sleep(4 * windowDrainIdle)
}

// unread is what the client sent and nobody read, with the framing.
func (p *emptyPair) unread() int64 { return p.cw.wireIn.Load() - p.cw.payloadRead.Load() }

// A Read that waits to send its window adjust has a full buffer behind it. The input stays
// charged until the client goes on, whatever the adjust waits for.
func TestWindowChargesWaitingAdjust(t *testing.T) {
	const readers, rekeyAfter = 8, 1 << 20
	for name, rekey := range map[string]uint64{
		"the client takes nothing":                0,
		"the client leaves the key exchange open": rekeyAfter,
	} {
		t.Run(name, func(t *testing.T) {
			p := newEmptyPair(t, 1+readers, rekey)
			for _, ch := range p.chans[1:] {
				go func() { _, _ = io.Copy(io.Discard, ch) }()
			}
			p.still()
			last := p.standing(t)
			if rekey > 0 {
				require.Less(t, last, int64(2*rekeyAfter), "positive control: it waits for the key exchange, not for the socket")
			}
			for _, ch := range p.client[1:] {
				go func() { _, _ = ch.Write(make([]byte, windowChannelWindowSize)) }()
			}
			require.Eventually(t, func() bool { return p.unread() > readers*windowChannelWindowSize*3/4 }, 10*time.Second, 10*time.Millisecond, "the input came and stays")
			for range 4 {
				p.tick()
				for _, ch := range p.chans[1:] {
					assert.Greater(t, ch.occupancy(), int64(windowChannelWindowSize/2))
				}
			}
			p.deaf.wake()
			require.Eventually(t, func() bool { return p.unread() < 1<<20 }, 10*time.Second, 10*time.Millisecond, "the client goes on")
		})
	}
}

// A quiet channel whose Read waits for data beside an upload is not charged for the upload.
func TestWindowQuietChannelIsFree(t *testing.T) {
	p := newEmptyPair(t, 4, 0)
	for _, ch := range p.chans {
		go func() { _, _ = io.Copy(io.Discard, ch) }()
	}
	const upload = 8 << 20
	_, err := p.client[0].Write(make([]byte, upload))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return p.cw.payloadRead.Load() == upload }, 10*time.Second, time.Millisecond)
	p.tick()
	require.Eventually(t, func() bool {
		p.tick()
		for _, ch := range p.chans {
			if ch.occupancy() > 0 || time.Since(time.Unix(0, ch.lastEmpty.Load())) > windowTick {
				return false
			}
		}
		return true
	}, 10*time.Second, time.Millisecond)
}

// heldChannel is a channel whose writes wait.
type heldChannel struct {
	gossh.Channel
	free chan struct{}
}

func (c heldChannel) Write(p []byte) (int, error) { <-c.free; return len(p), nil }

// The answer is for the Read it was asked about: when that one returned meanwhile, it had
// data, and the baseline stays.
func TestEmptyQuestionIsForOneRead(t *testing.T) {
	ch := &windowChannel{cw: &connWindow{}, Channel: heldChannel{free: make(chan struct{})}}
	ch.cw.wireIn.Store(1 << 20)
	ch.readSeq.Store(7)
	ch.lastTickSeq.Store(7)
	ch.inRead.Store(true)
	ch.maybeResetBlocked()
	require.True(t, ch.asking.Load())
	ch.readSeq.Store(8)
	close(ch.Channel.(heldChannel).free)
	require.Eventually(t, func() bool { return !ch.asking.Load() }, 5*time.Second, time.Millisecond)
	assert.Zero(t, ch.baseline.Load())
}

// answerChannel answers the question with write.
type answerChannel struct {
	gossh.Channel
	write func() error
}

func (c answerChannel) Write([]byte) (int, error) { return 0, c.write() }

// Only when all of the question is answered and the Read still waits is the buffer empty.
func TestEmptyQuestionInDoubt(t *testing.T) {
	const input = 1 << 20
	for name, tc := range map[string]struct {
		waits    int   // so many writes return, the next one waits
		err      error // of the writes
		returned bool  // the Read returns right after them
		baseline int64
	}{
		"the read waits for data":                 {waits: 2, baseline: input},
		"the first write overtook an adjust":      {waits: 1},
		"the read returns once its adjust is out": {waits: 2, returned: true},
		"the output ended":                        {waits: 2, err: io.EOF},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				left, free := tc.waits, make(chan struct{})
				ch := &windowChannel{cw: &connWindow{}, Channel: answerChannel{write: func() error {
					if left == 0 {
						<-free
					}
					left--
					return tc.err
				}}}
				ch.cw.wireIn.Store(input)
				ch.inRead.Store(true)
				ch.maybeResetBlocked()
				time.Sleep(windowDrainIdle / 2)
				if tc.returned {
					ch.readSeq.Add(1)
				}
				time.Sleep(windowTick)
				assert.Equal(t, tc.baseline, ch.baseline.Load())
				close(free)
				time.Sleep(windowTick) // the question ends in the bubble
			})
		})
	}
}

// The question rests on the library: a write of no bytes waits for a write or an adjust of the
// same channel that is on its way, and sends nothing. Red here after an update of x/crypto:
// read sshwindowempty.go again.
func TestEmptyWriteWaitsForWrite(t *testing.T) {
	p := newEmptyPair(t, 2, 0)
	sent := p.cw.written.Load()
	require.True(t, p.chans[0].writeNothing())
	require.True(t, p.chans[1].writeNothing())
	assert.Equal(t, sent, p.cw.written.Load(), "nothing is sent")
	p.deaf.deaf.Store(true)
	output := make(chan error, 1)
	go func() { _, err := p.chans[0].Write(make([]byte, windowChannelWindowSize)); output <- err }()
	require.Less(t, p.standing(t), int64(windowChannelWindowSize), "positive control: the output waits")
	back := make(chan bool, 1)
	go func() { back <- p.chans[0].writeNothing() }()
	ended := make(chan error, 1)
	go func() {
		time.Sleep(50 * time.Millisecond)
		ended <- p.chans[0].CloseWrite()
	}()
	select {
	case <-back:
		t.Fatal("it did not wait")
	case <-time.After(500 * time.Millisecond):
	}
	p.deaf.wake()
	select {
	case err := <-ended:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Error("CloseWrite waits for the question")
	}
	assert.True(t, <-back)
	assert.NoError(t, <-output)
	assert.False(t, p.chans[0].writeNothing(), "no question after CloseWrite")
}

// The question beside writes without a pause, of output and of stderr: the client gets every
// byte as it was sent.
func TestEmptyWriteBesideOutput(t *testing.T) {
	const size = 8 << 20
	p := newEmptyPair(t, 1, 0)
	ch := p.chans[0]
	want := make([]byte, size)
	for i := range want {
		want[i] = byte(i * 7 >> 3)
	}
	done := make(chan struct{})
	asked := make(chan int, 1)
	go func() {
		n := 0
		for ; !closed(done); n++ {
			_ = ch.writeNothing()
			_, _ = ch.Stderr().Write(nil)
		}
		asked <- n
	}()
	outputs := []struct {
		in  io.Writer
		out io.Reader
	}{{ch, p.client[0]}, {ch.Stderr(), p.client[0].Stderr()}}
	same := make(chan bool, len(outputs))
	for _, o := range outputs {
		go func() {
			for left, n := want, 1; len(left) > 0; n = n*3%100_003 + 1 { // blocks of changing size: the library grows its buffer
				k := min(n, len(left))
				if _, err := o.in.Write(left[:k]); err != nil {
					return
				}
				left = left[k:]
			}
		}()
		go func() {
			got := make([]byte, size)
			_, err := io.ReadFull(o.out, got)
			same <- err == nil && bytes.Equal(got, want)
		}()
	}
	for range outputs {
		assert.True(t, <-same)
	}
	close(done)
	assert.Greater(t, <-asked, 100, "positive control")
}

// With every channel of a connection open on a client that takes nothing there is one
// question for a channel, however many ticks there are, and none is left after the client.
func TestEmptyQuestionsEnd(t *testing.T) {
	p := newEmptyPair(t, windowMaxChannelsPerConn, 0)
	stacks := make([]byte, 16<<20)
	questions := func() int {
		return bytes.Count(stacks[:runtime.Stack(stacks, true)], []byte("created by github.com/werbot/werbot/internal/gateway.(*windowChannel).maybeResetBlocked"))
	}
	for _, ch := range p.chans[1:] {
		go func() { _, _ = io.Copy(io.Discard, ch) }()
	}
	p.still()
	require.Eventually(t, func() bool { return p.cw.written.Load() > emptySocket }, 10*time.Second, time.Millisecond)
	const waiting = 64 // so many get input to adjust for; some of the adjusts still fit into the socket
	for _, ch := range p.client[1 : 1+waiting] {
		go func() { _, _ = ch.Write(make([]byte, windowChannelWindowSize/4)) }()
	}
	require.Eventually(t, func() bool { return p.unread() > waiting*windowChannelWindowSize/8 }, 10*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { p.tick(); return questions() >= waiting/2 }, 10*time.Second, time.Millisecond)
	var most time.Duration
	for range 10 {
		start := time.Now()
		p.b.sweep(start)
		most = max(most, time.Since(start))
	}
	n := questions()
	t.Logf("%d questions wait; a tick with %d channels takes %v at most", n, len(p.chans), most)
	assert.Greater(t, n, waiting/4, "positive control")
	assert.LessOrEqual(t, n, len(p.chans))
	require.NoError(t, p.conn.Close())
	assert.Eventually(t, func() bool { return questions() == 0 }, 5*time.Second, 20*time.Millisecond)
}

// orderedChannel is a channel with one block of input whose Close waits for closing.
type orderedChannel struct {
	t       *testing.T
	closing chan struct{}
	left    int
	end     chan struct{}
}

func (c *orderedChannel) Close() error { <-c.closing; return nil }
func (c *orderedChannel) Read(p []byte) (int, error) {
	assert.True(c.t, closed(c.closing), "a read before the close is written")
	if c.left == 0 {
		<-c.end
		return 0, io.EOF
	}
	c.left--
	return len(p), nil
}

// The discard reads only after the close is written, and what it did not read stays charged
// until then: before, a read that waits may be one that sends a window adjust.
func TestDiscardReadsAfterClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ch := &orderedChannel{t: t, closing: make(chan struct{}), left: 3, end: make(chan struct{})}
		start := time.Now()
		done := make(chan time.Duration, 1)
		gracefulChannelClose(ch, nil, windowDrainGrace, func() { done <- time.Since(start) })
		time.Sleep(windowDrainGrace / 2)
		synctest.Wait()
		require.Empty(t, done)
		close(ch.closing)
		assert.Equal(t, windowDrainGrace/2+windowDrainIdle, <-done)
		close(ch.end)
	})
}
