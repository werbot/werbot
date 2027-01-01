package gateway

import (
	"bytes"
	"context"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

// digitFilter is a SessionFilter that replaces every digit with '#'. Its
// streams hold an unfinished line until the next newline or Close;
// streams counts the streams it opened, in keeps what they got.
type digitFilter struct {
	streams atomic.Int64
	in      eventLog
}

func hashDigits(v []byte) []byte {
	out := slices.Clone(v)
	for i, b := range out {
		if b >= '0' && b <= '9' {
			out[i] = '#'
		}
	}
	return out
}

func (*digitFilter) Cell(_ string, v []byte) []byte { return hashDigits(v) }
func (*digitFilter) JSON(v []byte) ([]byte, error)  { return hashDigits(v), nil }
func (f *digitFilter) Stream(dst io.Writer) io.WriteCloser {
	f.streams.Add(1)
	return &digitStream{f: f, dst: dst}
}

type digitStream struct {
	f    *digitFilter
	dst  io.Writer
	tail []byte
}

func (s *digitStream) Write(p []byte) (int, error) {
	s.f.in.add(string(p))
	s.tail = append(s.tail, p...)
	i := bytes.LastIndexByte(s.tail, '\n')
	if i < 0 {
		return len(p), nil
	}
	line := hashDigits(s.tail[:i+1])
	s.tail = slices.Clone(s.tail[i+1:])
	if _, err := s.dst.Write(line); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *digitStream) Close() error {
	if len(s.tail) == 0 {
		return nil
	}
	_, err := s.dst.Write(hashDigits(s.tail))
	s.tail = nil
	return err
}

// logSink is a recording that logs output, input and markers into log as
// "out:", "in:", "m:" and its Close as "close" ("close-before-end" when the
// session end was not spooled yet); an output after the end is
// "out-after-end:".
type logSink struct {
	ended func() bool
	log   *eventLog
}

func (s logSink) Output(p []byte) {
	if s.ended() {
		s.log.add("out-after-end:" + string(p))
		return
	}
	s.log.add("out:" + string(p))
}
func (s logSink) Input(p []byte)  { s.log.add("in:" + string(p)) }
func (logSink) Resize(int, int)   {}
func (s logSink) Marker(m string) { s.log.add("m:" + m) }
func (logSink) Event(any) error   { return nil }
func (logSink) Flush() error      { return nil }
func (s logSink) Close(context.Context) error {
	ev := "close-before-end"
	if s.ended() {
		ev = "close"
	}
	s.log.add(ev)
	return nil
}

// eventLog is an ordered log shared by the client and the recording.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(e string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *eventLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

// clientLog is a client writer that logs what it gets as "<name>:".
type clientLog struct {
	name string
	log  *eventLog
}

func (c clientLog) Write(p []byte) (int, error) {
	c.log.add(c.name + ":" + string(p))
	return len(p), nil
}

// digitEnv is a filter env whose spy filters every session with a new
// digitFilter (kept in filters), or none when off, and whose sessions record
// into log.
func digitEnv(t *testing.T, on bool) (*pipeEnv, *eventLog, *[]*digitFilter) {
	t.Helper()
	spy := &filterSpy{}
	var mu sync.Mutex
	filters := &[]*digitFilter{}
	if on {
		spy.set(func(context.Context) (sdk.SessionFilter, error) {
			mu.Lock()
			defer mu.Unlock()
			f := &digitFilter{}
			*filters = append(*filters, f)
			return f, nil
		})
	}
	e := newFilterEnv(t, spy)
	log := &eventLog{}
	e.p.cfg.Recording = func(id uuid.UUID, _, _ int, _ string) RecordingSink {
		ended := func() bool { return slices.Contains(e.p.spool.PendingEnds(), id) || len(e.f.endsOf(id)) > 0 } // spooled or sent
		return logSink{ended: ended, log: log}
	}
	return e, log, filters
}

// card writes "card 4111\r\n" as a connector does: recorded, then to w.
func card(s *Session, w io.Writer) error {
	line := []byte("card 4111\r\n")
	s.Recording.Output(line)
	_, err := w.Write(line)
	return err
}
