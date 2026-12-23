package httpproxy

import (
	"bytes"
	"errors"
	"io"
	"strconv"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/werbot/werbot/internal/gateway"
)

// textChunk is how much of a StreamText answer is read at once.
const textChunk = 32 << 10

// errStreamPanic ends a StreamText answer whose copy panicked; the panic value,
// which may hold content, is not kept.
const errStreamPanic = refusedAnswer("werbot: response stream failed")

// textReader is the text src as filter passes it on. A filter may write a part of
// a line later, on a goroutine of its own, so it writes into a pipe: what it gives
// is read at once and in order, also while src is idle, and a slow reader stops
// the filter and so src.
type textReader struct {
	src     io.ReadCloser
	filter  *gateway.Filter
	foreign error // of a text the filter would read as other characters

	pr   *io.PipeReader
	buf  []byte
	done chan struct{} // closed when copy has ended; nil until the first next
}

// next is what the filter gives next; the first call starts the copy.
func (t *textReader) next() ([]byte, error) {
	if t.done == nil {
		pr, pw := io.Pipe()
		t.pr, t.buf, t.done = pr, make([]byte, textChunk), make(chan struct{})
		go t.copy(&filterOut{pw: pw})
	}
	n, err := t.pr.Read(t.buf)
	return t.buf[:n], err
}

// Close ends src and waits for the copy: after it nothing is written.
func (t *textReader) Close() error {
	if t.done == nil {
		return t.src.Close()
	}
	_ = t.pr.Close() // a write that waits for the reader ends first
	err := t.src.Close()
	<-t.done
	return err
}

// copy passes src through the filter to out until either ends. The tail the filter
// holds goes out only at the end of src: after a break it may be a part of a value.
func (t *textReader) copy(out *filterOut) {
	defer close(t.done)
	w := t.filter.Stream(out)
	err := t.pass(w)
	if !errors.Is(err, io.EOF) {
		out.end(err)
		_ = w.Close() // its tail goes nowhere
		return
	}
	if failed := w.Close(); failed != nil {
		err = filterFailure(failed)
	}
	out.end(err)
}

// pass writes src to w; the error, io.EOF at the end of src, is why it stopped. A
// NUL byte is of UTF-16 or of no text at all: a value would not be found. It runs
// on the goroutine of copy, where no caller recovers: a panic of src ends the
// answer (the Filter turns one of its own methods into its failure). The escapes of
// JSON are decoded first (unescape), for the filter reads text.
func (t *textReader) pass(w io.Writer) (err error) {
	defer func() {
		if recover() != nil {
			err = errStreamPanic
		}
	}()
	buf, held := make([]byte, textChunk), 0 // held bytes at the start of buf wait for the rest of an escape
	for {
		n, end := t.src.Read(buf[held:])
		if bytes.IndexByte(buf[held:held+n], 0) >= 0 {
			return t.foreign
		}
		text, cut := unescape(buf[:held+n])
		if errors.Is(end, io.EOF) {
			text = append(text, cut...)
		}
		if len(text) > 0 {
			if _, err := w.Write(text); err != nil {
				return filterFailure(err)
			}
		}
		if end != nil {
			return end
		}
		held = copy(buf, cut)
	}
}

// unescape is b, a part of a text that may hold JSON anywhere, with the characters
// that its \u escapes stand for, and cut, what may be the start of an escape at the
// end of b. The JSON keeps its values. An escape stays when its character would
// change the JSON (a quote, a backslash), or a terminal that shows the text (one
// that is not graphic), and half of a surrogate pair does too.
func unescape(b []byte) (text, cut []byte) {
	i := bytes.IndexByte(b, '\\')
	if i < 0 {
		return b, nil
	}
	text = make([]byte, 0, len(b))
	for ; i >= 0; i = bytes.IndexByte(b, '\\') {
		text, b = append(text, b[:i]...), b[i:]
		n, r := escape(b)
		switch {
		case n > len(b):
			return text, b
		case r != 0:
			text = utf8.AppendRune(text, r)
		default:
			text = append(text, b[:n]...)
		}
		b = b[n:]
	}
	return append(text, b...), nil
}

// escape reads the escape b starts with: its length, which is past the end of b for
// one that b may have cut, and the character to put in its place, 0 for none.
func escape(b []byte) (n int, r rune) {
	const short, long = len(`\n`), len(`\u0000`)
	if len(b) < short {
		return short, 0
	}
	if b[1] != 'u' {
		return short, 0
	}
	digits := b[short:min(long, len(b))]
	if len(bytes.TrimLeft(digits, "0123456789abcdefABCDEF")) > 0 { // no JSON
		return short, 0
	}
	if len(b) < long {
		return long, 0
	}
	v, _ := strconv.ParseUint(string(digits), 16, 16) // of four hex digits
	if r = rune(v); !unicode.IsGraphic(r) || r == '"' || r == '\\' {
		return long, 0
	}
	return long, r
}

// filterOut is where a filter writes to, from any goroutine.
type filterOut struct {
	mu sync.Mutex
	pw *io.PipeWriter
}

func (o *filterOut) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.pw.Write(p)
}

// end gives the reader err after the write that runs: a later one is refused.
func (o *filterOut) end(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	_ = o.pw.CloseWithError(err) // never an error
}
