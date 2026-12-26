package gateway

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"time"
)

// causeLost ends a web session whose stream broke without a close frame
// (a server replica died).
const causeLost endCause = "error"

// leftCheck is how long input waits for the session before report asks the
// server whether the stream still runs.
const leftCheck = 5 * time.Second

// serveTerminal opens r on st and runs it until it ends; a browser close
// cancels the open too. An Open error is written as on SSH and closes st by
// its kind; a connector error or panic, or a failed output filter, after Run
// closes it with "error"; any other end, a gateway cut included, "closed".
func serveTerminal(ctx context.Context, p *Pipeline, st relayStream, r OpenRequest) {
	_ = st.Taken(0) // before any output: the browser waits for the reports from now on
	term := newWebTerminal(st)
	r.Notice = term
	sctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go term.pump(cancel)
	go term.report()
	defer term.Close()
	s, c, err := openWeb(sctx, p, r)
	if err != nil {
		say(term, openText(err, r.Resource, r.Kind, p.ctl.Policy()))
		_ = st.Close(streamCloseReason(err))
		return
	}
	s.Terminal = &Terminal{ReadWriter: term, Term: "xterm-256color", Window: r.Window, Resize: term.resize, SetExitStatus: func(int) {}}
	err = p.Run(sctx, s, c)
	switch {
	case connectorFailed(sctx, s, err):
		say(term, runText(err, r.Resource))
		_ = st.Close("error")
	case s.filterFailed(): // the terminal read "PII filter failed"
		_ = st.Close("error")
	default:
		_ = st.Close("closed")
	}
}

// connectorFailed reports whether Run of s under ctx ended with err because
// its connector failed or panicked, not because the session was cut or left.
func connectorFailed(ctx context.Context, s *Session, err error) bool {
	return err != nil && (errors.Is(err, errConnectorPanic) || !s.cut && ctx.Err() == nil)
}

// endCauseOf is the cancel cause of a stream that ended with Read error err:
// none for a close by the other side, causeLost for a broken stream.
func endCauseOf(err error) error {
	if _, closed := errors.AsType[streamCloseError](err); closed {
		return nil
	}
	return causeLost
}

// webTerminal is the terminal of a web session: output goes to the stream,
// input and window changes come from it through pump. Closing it ends the
// input once the session is over: a pump blocked on it returns.
type webTerminal struct {
	*io.PipeReader
	st     relayStream
	inW    *io.PipeWriter
	resize chan Window
	held   atomic.Bool   // pump waits for the session to take input
	taken  atomic.Int64  // bytes the session took and report has not sent
	more   chan struct{} // input begins to wait or taken grew; closed with pump
}

func newWebTerminal(st relayStream) *webTerminal {
	r, w := io.Pipe()
	return &webTerminal{PipeReader: r, st: st, inW: w, resize: make(chan Window, 1), more: make(chan struct{}, 1)}
}

func (t *webTerminal) Write(p []byte) (int, error) {
	if err := t.st.Write(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// pump reads the stream until it ends: data becomes input, a window the
// latest window change. A close from the browser ends the session as
// closed, a broken stream with causeLost. Once the input is closed the rest is
// read for that end alone.
func (t *webTerminal) pump(cancel context.CancelCauseFunc) {
	defer close(t.resize)
	defer close(t.more)
	for {
		data, cols, rows, _, err := t.st.Read() // no command reaches a user's own session
		switch {
		case err != nil:
			_ = t.inW.Close() // the connector reads EOF
			cancel(endCauseOf(err))
			return
		case cols > 0:
			select { // only the latest window waits for the connector
			case <-t.resize:
			default:
			}
			t.resize <- Window{Cols: cols, Rows: rows}
		default:
			t.held.Store(true)
			t.wake() // the wait begins
			_, err := t.inW.Write(data)
			t.held.Store(false)
			if err != nil {
				continue
			}
			t.taken.Add(int64(len(data)))
			t.wake()
		}
	}
}

// wake has report start its leftCheck anew and send what the session took.
func (t *webTerminal) wake() {
	select {
	case t.more <- struct{}{}:
	default: // report has not run since the last one
	}
}

// report tells the server how much of the input the session took, until pump
// ends. It is not part of pump: output that the browser does not take holds up
// a report and must not hold up the input. While pump is held it does not read
// that the stream ended, so report asks with an empty one: a send on a stream
// that is over fails with io.EOF, at any other time it waits. The closed input
// then lets pump read the end.
func (t *webTerminal) report() {
	tick := time.NewTicker(leftCheck)
	defer tick.Stop()
	for {
		select {
		case _, ok := <-t.more:
			if !ok {
				return
			}
			tick.Reset(leftCheck)
			if n := t.taken.Swap(0); n > 0 {
				_ = t.st.Taken(int(n)) // pump or the next question reads the end
			}
		case <-tick.C:
			if t.held.Load() && errors.Is(t.st.Taken(0), io.EOF) {
				_ = t.inW.Close()
				return
			}
		}
	}
}
