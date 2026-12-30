package kubeproxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/moby/spdystream"
)

// execConn is the connection of one command to the API server.
//
// It is github.com/moby/spdystream and not the package of k8s.io/streaming around
// it: that one waits 30 s for the answer to a stream, also on a connection that is
// over, and its Close waits for ever for a stream that was opened meanwhile.
type execConn struct {
	conn    *peerConn
	sc      *spdystream.Connection
	streams [channels]*spdystream.Stream
	copied  chan error // of an output, when it is over
	outputs int
}

// open opens a stream for each of s and for the status.
func (e *execConn) open(ctx context.Context, s Streams) error {
	ctx, cancel := context.WithTimeout(ctx, upgradeWait)
	defer cancel()
	sc, err := spdystream.NewConnection(clusterConn{e.conn}, false)
	if err != nil {
		return err
	}
	e.sc = sc
	left, err := e.create([channels]bool{s.Stdin != nil, s.Stdout != nil, s.Stderr != nil, true, s.Resize != nil})
	e.conn.frames = newSPDYFrames(false, len(left), e.conn.held)
	e.conn.frames.left = left
	// Only now, for an answer to a stream sc does not know yet would be lost, and
	// also after an error: nothing else ends the goroutines of sc.
	go sc.Serve(spdystream.NoOpStreamHandler) // no stream of the cluster comes this far
	if err == nil && e.opened(ctx) {
		go e.ping(time.NewTicker(beatEvery))
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return ErrTruncated
}

// create asks for the streams of want and returns what the cluster may send on each.
func (e *execConn) create(want [channels]bool) (map[uint32]int64, error) {
	left := map[uint32]int64{}
	for ch, name := range streamNames {
		if want[ch] {
			s, err := e.sc.CreateStream(http.Header{"streamType": {name}}, nil, false)
			if err != nil {
				return left, err
			}
			e.streams[ch], left[s.Identifier()] = s, clusterSends[ch]
		}
	}
	return left, nil
}

// opened waits until the cluster answered for each stream. One that did and left
// ran a short command. The end of ctx is no case of the other two: sc reads no
// further when the cluster sends more than sc queues.
func (e *execConn) opened(ctx context.Context) bool {
	select {
	case <-e.conn.frames.opened:
	case <-e.sc.CloseChan():
	case <-ctx.Done():
	}
	select {
	case <-e.conn.frames.opened:
		return true
	default:
		return false
	}
}

// ping keeps the balancers on the way awake until the connection is over. A connection
// that brings data, or whose data waits for the client, gets none: the cluster may have
// closed it already, and its kernel drops what it did not send yet, the status too, at the
// first byte that comes then.
func (e *execConn) ping(t *time.Ticker) {
	defer t.Stop()
	for id := uint32(1); ; { // as sc numbers them
		select {
		case <-t.C:
			if !e.conn.frames.quiet() {
				continue
			}
			e.conn.frames.asked.Store(id)
			_, _ = e.sc.Ping() // returns with the answer or the end
			id += 2
		case <-e.sc.CloseChan():
			return
		}
	}
}

// run connects the streams and waits for the outputs and then for the status: the
// other way round the last output could be lost. An output may go on after the status, if
// the command left a process behind; one that broke off then makes no success.
func (e *execConn) run(ctx context.Context, s Streams) error {
	ended := make(chan error, 1)
	go func() { ended <- readStatus(e.sent(chanError)) }()
	e.copied = make(chan error, 2)
	for ch, w := range map[int]io.Writer{chanStdout: s.Stdout, chanStderr: s.Stderr} {
		if w != nil {
			e.outputs++
			go func() {
				_, err := io.Copy(w, e.sent(ch))
				e.copied <- err
			}()
		}
	}
	if s.Stdin != nil {
		go e.input(s.Stdin)
	}
	if s.Resize != nil {
		go e.sizes(s.Resize)
	}
	if err := e.written(ctx); err != nil {
		return err
	}
	select {
	case err := <-ended:
		if err == nil && !e.whole() {
			return ErrTruncated
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// whole tells whether the cluster ended the outputs, once they are over.
func (e *execConn) whole() bool {
	for _, s := range e.streams[chanStdout : chanStderr+1] {
		if s != nil && !e.conn.frames.over(s.Identifier()) {
			return false
		}
	}
	return true
}

// sent is what the cluster sends on channel ch.
func (e *execConn) sent(ch int) io.Reader { return &heldFrames{s: e.streams[ch], held: e.conn.held} }

// written waits until the outputs are over.
func (e *execConn) written(ctx context.Context) error {
	for e.outputs > 0 {
		select {
		case err := <-e.copied:
			e.outputs-- // also after an error: end waits for the others
			if err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// input passes r to the command. Only the end of r ends the input there: after an
// error the command would take half of it for the whole.
func (e *execConn) input(r io.Reader) {
	if _, err := io.Copy(e.streams[chanStdin], struct{ io.Reader }{r}); err == nil { // the struct: pieces of 32 KiB, whatever r is
		_ = e.streams[chanStdin].Close()
	}
}

func (e *execConn) sizes(sizes <-chan TerminalSize) {
	for enc := json.NewEncoder(e.streams[chanResize]); ; {
		select {
		case s, ok := <-sizes:
			if !ok || enc.Encode(s) != nil {
				return
			}
		case <-e.sc.CloseChan():
			return
		}
	}
}

// end closes the connection and waits until the outputs are over, endGrace at
// most: one may wait for a client that reads nothing.
func (e *execConn) end() {
	_ = e.conn.Close()
	for _, s := range e.streams { // frees who waits on them
		if s != nil {
			_ = s.Reset()
		}
	}
	e.conn.held.drop()
	timer := time.NewTimer(endGrace)
	defer timer.Stop()
	for ; e.outputs > 0; e.outputs-- {
		select {
		case <-e.copied:
		case <-timer.C:
			return
		}
	}
}
