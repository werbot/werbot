package httpproxy

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
)

// maxStreamLine is the longest line of a StreamLines answer, its line feed
// included.
const maxStreamLine = 1 << 20

// errLongLine ends a StreamLines answer at a line past maxStreamLine.
const errLongLine = refusedAnswer("werbot: response line exceeds 1 MiB")

// StreamMode is how an answer passes the session's masking and output filter.
type StreamMode int

const (
	// StreamNone holds the answer whole: the only way that finds a value
	// wherever it stands, but an answer without an end never arrives.
	StreamNone StreamMode = iota
	// StreamLines passes one JSON value per line as each line comes.
	StreamLines
	// StreamText passes a text through the filter as it comes. An agent's text
	// is still held whole while the session masks: a secret of several lines
	// would not be found in one of them. A text with a NUL byte is refused; any
	// other text that is no UTF-8 goes to the filter as it is, as in a terminal,
	// where StreamNone refuses it. The \u escapes of JSON reach the filter, and so
	// the client, as the characters they stand for (unescape); in HTML or XML one of
	// them could be read as markup, so these are refused.
	StreamText
)

// streaming is m that asks stream how an answer passes it.
func (m *answerMask) streaming(stream func(*http.Response) StreamMode) *answerMask {
	if m != nil {
		m.stream = stream
	}
	return m
}

// streamMode is how resp passes m.
func (m *answerMask) streamMode(resp *http.Response) StreamMode {
	if m.stream == nil {
		return StreamNone
	}
	mode := m.stream(resp)
	if mode == StreamText && (m.mask != nil || len(m.paths) > 0) {
		return StreamNone
	}
	return mode
}

// streamed makes the body of resp, of media type mt, one that is masked and
// filtered part by part as mode says, without trailers and of unknown length. A
// type that mode does not read is a refusedAnswer.
func (m *answerMask) streamed(resp *http.Response, mt string, mode StreamMode) error {
	refused := unmaskable(m.format(resp))
	body := &streamBody{Closer: resp.Body, m: m}
	switch {
	case mode == StreamLines && strings.Contains(mt, "json"):
		body.next = (&lineReader{src: bufio.NewReader(resp.Body), m: m, pass: m.filtered(resp, true, m.json)}).next
	case mode == StreamText && (mt == "" || strings.HasPrefix(mt, "text/") && mt != "text/html" && mt != "text/xml"):
		t := &textReader{src: resp.Body, filter: m.filter, foreign: refused}
		body.next, body.Closer = t.next, t
	default:
		return refused
	}
	resp.Body, resp.ContentLength, resp.Trailer = &noTrailers{body, resp}, -1, nil
	resp.Header.Del("Content-Length")
	return nil
}

// streamBody is a body that comes from next part by part, each ready to be
// passed on and valid until the following call. A part counts in the buffer of the
// session until the client has it, and all of them for the limit of an agent.
type streamBody struct {
	io.Closer // of the source of next
	m         *answerMask
	next      func() ([]byte, error)
	part      []byte // what is left of the last part
	sent      int64
	err       error
}

func (b *streamBody) Read(p []byte) (int, error) {
	for len(b.part) == 0 {
		if b.err != nil {
			return 0, b.err
		}
		_ = b.m.hold(0) // the last part is with the client; giving back never fails
		b.part, b.err = b.next()
		if b.sent += int64(len(b.part)); b.sent > b.m.limit {
			b.part, b.err = nil, overLimit(b.m.limit)
		} else if full := b.m.hold(int64(len(b.part))); full != nil {
			b.part, b.err = nil, full
		}
	}
	n := copy(p, b.part)
	b.part = b.part[n:]
	return n, nil
}

// lineReader reads src line by line through pass.
type lineReader struct {
	src  *bufio.Reader
	m    *answerMask
	pass func([]byte) ([]byte, error)
}

// next is the next line through pass, with its line feed; an empty line stays as
// it is. The last line may have none; one that a break cut off is dropped.
func (l *lineReader) next() ([]byte, error) {
	line, end := l.line()
	if end != nil && !errors.Is(end, io.EOF) {
		return nil, end
	}
	if len(bytes.TrimSpace(line)) == 0 {
		return line, end
	}
	text, feed := bytes.CutSuffix(line, []byte("\n"))
	out, err := l.pass(text)
	if err != nil {
		return nil, err
	}
	if feed {
		out = append(out, '\n')
	}
	return out, end
}

// line is the next line of src, taken from the buffer of the session as it comes.
func (l *lineReader) line() ([]byte, error) {
	var line []byte
	for {
		part, err := l.src.ReadSlice('\n')
		if len(line)+len(part) > maxStreamLine {
			return nil, errLongLine
		}
		line = append(line, part...)
		if full := l.m.hold(int64(len(line))); full != nil {
			return nil, full
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}
