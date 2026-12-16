package gateway

import (
	"context"
	"errors"
	"io"
)

// causeLost ends a web session whose stream broke without a close frame
// (a server replica died).
const causeLost endCause = "error"

// serveTerminal opens r on st and runs it until it ends; a browser close
// cancels the open too. An Open error is written as on SSH and closes st by
// its kind; a connector error or panic, or a failed output filter, after Run
// closes it with "error"; any other end, a gateway cut included, "closed".
func serveTerminal(ctx context.Context, p *Pipeline, st relayStream, r OpenRequest) {
	term := newWebTerminal(st)
	r.Notice = term
	sctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go term.pump(cancel)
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
}

func newWebTerminal(st relayStream) *webTerminal {
	r, w := io.Pipe()
	return &webTerminal{PipeReader: r, st: st, inW: w, resize: make(chan Window, 1)}
}

func (t *webTerminal) Write(p []byte) (int, error) {
	if err := t.st.Write(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// pump reads the stream until it ends: data becomes input, a window the
// latest window change. A close from the browser ends the session as
// closed, a broken stream with causeLost.
func (t *webTerminal) pump(cancel context.CancelCauseFunc) {
	defer close(t.resize)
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
			// ponytail: blocks while the connector reads no input, so a browser close
			// is seen only once it reads again, at idle timeout or max duration; read
			// into a bounded queue that ends the session on overflow if that matters.
			if _, err := t.inW.Write(data); err != nil {
				return // the session is over
			}
		}
	}
}
