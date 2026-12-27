package console

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"sync"
	"unicode/utf8"

	"github.com/werbot/werbot/internal/gateway"
)

const keyCtrlC = 0x03

// errInputOverflow is an escape sequence that filled the line editor's
// buffer: term.Terminal then reads into an empty slice.
var errInputOverflow = errors.New("console: input escape sequence too long")

// errLineRefused is a line that the line editor, or what waits for it, could not hold whole, or
// one with a character the editor would leave out.
var errLineRefused = errors.New("console: line refused")

// maxWaiting is how much input may wait for the line editor.
const maxWaiting = 64 << 10

// input is the user's terminal input. The pump records every byte; while a
// prompt waits for a line (armed) it passes the input, without bracketed-paste
// markers, to the line editor that reads it through Read; at any other time it
// drops it, and Ctrl-C calls the interrupt handler of the running check or line.
type input struct {
	rec *gateway.LiveSink

	mu        sync.Mutex
	more      *sync.Cond // buf grew or the input closed
	armed     bool
	closed    bool
	buf       []byte
	tail      []byte // the start of a paste marker split across reads
	interrupt func() // called with mu held: it must not block
	refused   bool   // the line lost a part: Read fails and input is dropped until disarm
	again     bool   // a Ctrl-C of its own came since skip started
	ctrlC     bool   // the last Read ended at Ctrl-C; read by the line editor's goroutine only
}

func newInput(src io.Reader, rec *gateway.LiveSink) *input {
	in := &input{rec: rec}
	in.more = sync.NewCond(&in.mu)
	go in.pump(src)
	return in
}

// pump reads src until it fails; the front closes it when the session ends.
func (in *input) pump(src io.Reader) {
	b := make([]byte, 32<<10)
	for {
		n, err := src.Read(b)
		if n > 0 {
			in.rec.Input(b[:n])
			in.feed(b[:n])
		}
		if err != nil {
			in.close()
			return
		}
	}
}

func (in *input) feed(p []byte) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.refused { // a Ctrl-C among other bytes may be part of a paste
		in.again = in.again || len(bytes.Trim(p, "\x03")) == 0
		in.more.Broadcast()
		return
	}
	if !in.armed {
		for range bytes.Count(p, []byte{keyCtrlC}) {
			if in.interrupt != nil {
				in.interrupt()
			}
		}
		return
	}
	if in.buf = append(in.buf, in.stripPaste(p)...); len(in.buf) > maxWaiting {
		in.refused, in.buf = true, nil
	}
	in.more.Broadcast()
}

// refuse drops the line that is typed.
func (in *input) refuse() {
	in.mu.Lock()
	in.refused, in.buf = true, nil
	in.mu.Unlock()
}

// skip drops the input until the user types a Ctrl-C of its own, or the input ends. No pause
// ends it: the rest of a paste may be slow.
func (in *input) skip() {
	in.mu.Lock()
	defer in.mu.Unlock()
	for in.refused, in.again = true, false; !in.again && !in.closed; {
		in.more.Wait()
	}
}

var pasteMarkers = [][]byte{[]byte("\x1b[200~"), []byte("\x1b[201~")}

// stripPaste takes the bracketed-paste markers out of p, keeping a trailing
// start of one for the next read: in paste mode term.Terminal would take
// control characters and lines of any length (Ruling G28). A NUL, which the
// editor ignores, stays in place of each, so what was around it cannot join.
func (in *input) stripPaste(p []byte) []byte {
	b := slices.Concat(in.tail, p)
	in.tail = nil
	for _, m := range pasteMarkers {
		b = bytes.ReplaceAll(b, m, []byte{0})
	}
	for i := max(0, len(b)-len(pasteMarkers[0])+1); i < len(b); i++ {
		if bytes.HasPrefix(pasteMarkers[0], b[i:]) || bytes.HasPrefix(pasteMarkers[1], b[i:]) {
			in.tail = bytes.Clone(b[i:])
			return b[:i]
		}
	}
	return b
}

// Read gives the line editor the input up to and including the first byte
// that ends or interrupts a line, so the editor never holds input typed after
// it; that byte comes alone, so a line refused before its end never returns. It
// gives whole characters only: the start of one waits for its rest, and at an
// invalid byte or U+FFFD, which the editor takes for one, it refuses the line.
// An empty p fails (Ruling G29); a closed input is io.EOF.
func (in *input) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, errInputOverflow
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	for !utf8.FullRune(in.buf) && !in.closed && !in.refused {
		in.more.Wait()
	}
	if in.refused {
		return 0, errLineRefused
	}
	if !utf8.FullRune(in.buf) {
		return 0, io.EOF
	}
	n := len(in.buf)
	if i := bytes.IndexAny(in.buf, "\r\n\x03"); i >= 0 {
		n = max(i, 1) // term also drops the echo of keys read with a Ctrl-C
	}
	n = min(n, len(p))
	if i := bytes.IndexRune(in.buf[:n], utf8.RuneError); i >= 0 { // invalid, or cut at n
		n = i
	}
	if n == 0 {
		in.refused, in.buf = true, nil
		return 0, errLineRefused
	}
	copy(p, in.buf[:n])
	in.ctrlC = in.buf[n-1] == keyCtrlC
	in.buf = in.buf[n:]
	return n, nil
}

// arm passes the input typed from now on to the line editor.
func (in *input) arm() {
	in.mu.Lock()
	in.armed, in.buf, in.tail, in.ctrlC = true, nil, nil, false
	in.mu.Unlock()
}

// disarm drops the input until the next arm; Ctrl-C calls interrupt. It reports whether the
// line since arm was refused.
func (in *input) disarm(interrupt func()) (refused bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	refused = in.refused
	in.armed, in.refused, in.interrupt = false, false, interrupt
	return refused
}

// close ends the input: Read returns io.EOF once buf is empty.
func (in *input) close() {
	in.mu.Lock()
	in.closed = true
	in.more.Broadcast()
	in.mu.Unlock()
}
