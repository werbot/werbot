package httpproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// What the filter writes later reaches the client while the upstream is idle, and
// the stream then holds nothing of the session's buffer.
func TestStreamTextIdleUpstream(t *testing.T) {
	parts := make(chan string, 1)
	p, rec := streamProxy(t, flushing(t, "text/plain", parts), gateway.SessionHooks{Filter: gateway.NewFilter(newQuietFilter())}, StreamText)
	res := open(t, p)
	defer func() { _ = res.Body.Close() }()
	for _, c := range [][2]string{{"one\n" + testPAN + " two", "one\n[pan] two"}, {" three\nfour", " three\nfour"}} {
		parts <- c[0]
		got := make([]byte, len(c[1]))
		_, err := io.ReadFull(res.Body, got)
		require.NoError(t, err)
		require.Equal(t, c[1], string(got))
		require.Eventually(t, func() bool { return p.answers.buffer.used.Load() == 0 }, 5*time.Second, time.Millisecond, "an idle stream holds nothing")
	}
	close(parts)
	rest, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	assert.Empty(t, rest)
	assert.Empty(t, lines(t, p, rec)[0].Error)
}

// A client that takes nothing loses nothing: the text comes whole and in order,
// also a part the filter writes meanwhile, and the upstream is not read ahead.
func TestStreamTextSlowClient(t *testing.T) {
	sf := newQuietFilter()
	parts := make(chan string, 2)
	p, _ := streamProxy(t, flushing(t, "text/plain", parts), gateway.SessionHooks{Filter: gateway.NewFilter(sf)}, StreamText)
	w := &heldWriter{ResponseRecorder: httptest.NewRecorder(), busy: make(chan struct{}), free: make(chan struct{})}
	free := sync.OnceFunc(func() { close(w.free) })
	defer free()
	done := serve(p, w, get("/x"))

	parts <- "one\ntwo"
	ends(t, w.busy, "the first line")
	ends(t, sf.late, "the late write")
	long := " three\n" + strings.Repeat("0123456789abcde\n", 1<<16)
	parts <- long
	close(parts)
	assert.Never(t, func() bool { return sf.got.Load() > 3*textChunk }, 100*time.Millisecond, 5*time.Millisecond, "the upstream is read ahead")
	free()
	ends(t, done, "the end of the request")
	assert.True(t, w.Body.String() == "one\ntwo"+long, "the client got another text")
}

// However a text stream ends, its goroutine ends, the filter's stream is closed and
// can write no more, the buffer is given back and the querylog says why it ended.
func TestStreamTextEnds(t *testing.T) {
	for _, c := range []struct {
		name, part string
		end        func(parts chan string, leave context.CancelFunc)
		got, err   string
	}{
		{"the end", "a\nb", func(parts chan string, _ context.CancelFunc) { close(parts) }, "a\nb", ""},
		{"the client leaves", "a\nb", func(_ chan string, leave context.CancelFunc) { leave() }, "a\nb", ""},
		{"a refused text", "a\nb", func(parts chan string, _ context.CancelFunc) { parts <- "\x00" }, "a\nb", "werbot: response format text/plain cannot be masked"},
		{"a filter that fails", "a\nb", func(parts chan string, _ context.CancelFunc) { parts <- "boom\n" }, "a\nb", "werbot: pii filter failed"},
	} {
		for _, stalled := range []bool{false, true} { // whether the client takes nothing meanwhile
			name := c.name
			if stalled {
				name += ", client stalled"
			}
			t.Run(name, func(t *testing.T) {
				leak := goleak.IgnoreCurrent()
				t.Cleanup(func() { goleak.VerifyNone(t, leak) }) // the last cleanup: the servers are closed
				sf := newQuietFilter()
				filter := gateway.NewFilter(sf)
				parts := make(chan string, 1)
				p, rec := streamProxy(t, flushing(t, "text/plain", parts), gateway.SessionHooks{Filter: filter}, StreamText)
				w := &heldWriter{ResponseRecorder: httptest.NewRecorder(), busy: make(chan struct{}), free: make(chan struct{})}
				free := sync.OnceFunc(func() { close(w.free) })
				defer free()
				if !stalled {
					free()
				}
				ctx, leave := context.WithCancel(t.Context())
				defer leave()
				done := serve(p, w, get("/x").WithContext(ctx))
				parts <- c.part
				ends(t, w.busy, "the first line")
				ends(t, sf.late, "the late write")
				c.end(parts, leave)
				free()
				ends(t, done, "the end of the request")

				want := []string{c.got}
				// Neither end waits for the filter: both may miss the late part, for sf.late comes before its write.
				if c.name == "the client leaves" || c.name == "a refused text" {
					want = append(want, "a\n")
				}
				assert.Contains(t, want, w.Body.String())
				assert.Equal(t, c.err, lines(t, p, rec)[0].Error)
				assert.Zero(t, p.answers.buffer.used.Load())
				if c.name != "a filter that fails" { // no method of a failed filter runs
					assert.Zero(t, sf.open.Load(), "the stream of the filter is closed")
				}
				_, err := filter.Cell("", []byte("x"))
				assert.Equal(t, c.name == "a filter that fails", err != nil, "only its own failure fails the filter")
				_, err = (*sf.dst.Load()).Write([]byte("late"))
				assert.Error(t, err, "nothing is written after the end")
			})
		}
	}
}

// startText starts a textReader whose filter holds "bc" back and, once the reader
// has "a\n", waits in its late write for the next call. up is the upstream's end.
func startText(t *testing.T, sf *quietFilter) (r *textReader, up *io.PipeWriter) {
	t.Helper()
	src, up := io.Pipe()
	r = &textReader{src: src, filter: gateway.NewFilter(sf)}
	go func() { _, _ = io.WriteString(up, "a\nbc") }()
	part, err := r.next()
	require.NoError(t, err)
	require.Equal(t, "a\n", string(part))
	ends(t, sf.late, "the late write")
	return r, up
}

// A break of the upstream does not take what the filter has given before it.
func TestTextReaderBreakKeepsLateWrite(t *testing.T) {
	r, up := startText(t, newQuietFilter())
	first := make([]byte, 1) // read, so the late write runs and waits: a break just before it would take it
	_, err := io.ReadFull(r.pr, first)
	require.NoError(t, err)
	require.Equal(t, "b", string(first))
	require.NoError(t, up.CloseWithError(io.ErrUnexpectedEOF))
	assert.Never(t, func() bool {
		select {
		case <-r.done:
			return true
		default:
			return false
		}
	}, 50*time.Millisecond, 5*time.Millisecond, "the copy ended before its write was read")
	part, err := r.next()
	require.NoError(t, err)
	assert.Equal(t, "c", string(part))
	_, err = r.next()
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.NoError(t, r.Close())
}

// Close ends a late write nobody reads and an upstream that sends nothing, and
// returns when the copy is over. One that never started closes the upstream only.
func TestTextReaderClose(t *testing.T) {
	sf := newQuietFilter()
	r, up := startText(t, sf)
	closed := make(chan struct{})
	go func() { defer close(closed); _ = r.Close() }()
	ends(t, closed, "the end of Close")
	select {
	case <-r.done:
	default:
		assert.Fail(t, "the copy runs on")
	}
	assert.Zero(t, sf.open.Load())
	_, err := up.Write([]byte("x"))
	require.ErrorIs(t, err, io.ErrClosedPipe)

	src, up := io.Pipe()
	require.NoError(t, (&textReader{src: src}).Close())
	_, err = up.Write([]byte("x"))
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

// panicBody is an answer's body whose Read panics after its text.
type panicBody struct{ io.Reader }

func (b panicBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err != nil {
		panic("read panicked on " + testPAN)
	}
	return n, nil
}

func (panicBody) Close() error { return nil }

// A panic while a text is copied ends that answer, not the process: the querylog
// names it without the panic's value. After one of the body the session goes on;
// after one of the filter, which then failed, it passes no text any more.
func TestStreamTextPanics(t *testing.T) {
	for _, c := range []struct {
		name         string
		body         io.ReadCloser
		first, next  string // the errors of the lines
		got, gotNext string
	}{
		{"body", panicBody{strings.NewReader("a\n")}, "werbot: response stream failed", "", "a\n", "a\n"},
		{"filter", io.NopCloser(strings.NewReader("a boom\n")), "werbot: pii filter failed", "werbot: pii filter failed", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			leak := goleak.IgnoreCurrent()
			t.Cleanup(func() { goleak.VerifyNone(t, leak) }) // the last cleanup: the servers are closed
			sf := newQuietFilter()
			p, rec := streamProxy(t, newUpstream(t, nil), gateway.SessionHooks{Filter: gateway.NewFilter(sf)}, StreamText)
			bodies := make(chan io.ReadCloser, 2)
			bodies <- c.body
			bodies <- io.NopCloser(strings.NewReader("a\n"))
			p.rp.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/plain"}}, Body: <-bodies, ContentLength: -1, Request: r}, nil
			})
			ask := func() (string, error) {
				res, err := fetch(t, p)
				if err != nil { // it broke before its headers were flushed
					return "", err
				}
				defer func() { _ = res.Body.Close() }()
				b, err := io.ReadAll(res.Body)
				return string(b), err
			}
			got, err := ask()
			require.Error(t, err, "the client sees the break")
			assert.Equal(t, c.got, got)
			got, err = ask()
			assert.Equal(t, c.next == "", err == nil)
			assert.Equal(t, c.gotNext, got)
			es := lines(t, p, rec)
			require.Len(t, es, 2)
			assert.Equal(t, []string{c.first, c.next}, []string{es[0].Error, es[1].Error})
			if c.name == "body" { // no method of a failed filter runs
				assert.Zero(t, sf.open.Load(), "the streams of the filter are closed")
			}
		})
	}
}

// A part of a text that does not fit into the rest of the session's buffer ends
// the stream.
func TestStreamTextBuffer(t *testing.T) {
	u := answering(t, http.StatusOK, map[string]string{"Content-Type": "text/plain"}, "0123456789\n")
	h := gateway.SessionHooks{Filter: gateway.NewFilter(newQuietFilter())}
	for free, want := range map[int64]string{10: string(errBufferFull), 11: ""} {
		p, rec := streamProxy(t, u, h, StreamText)
		require.True(t, p.answers.buffer.take(dbproxy.MaxFilterBuffer-free))
		w := do(p, get("/x"))
		assert.Equal(t, want == "", w.Body.String() == "0123456789\n")
		assert.Equal(t, want, lines(t, p, rec)[0].Error)
	}
}

// What stands after the last whole part of an answer that breaks off is dropped:
// a filter cannot judge a part of a value.
func TestStreamCutOff(t *testing.T) {
	for _, c := range []struct {
		ctype     string
		mode      StreamMode
		body, got string
	}{{"application/json", StreamLines, event + "4111", wantEvent}, {"text/plain", StreamText, "a\n4111", "a\n"}} {
		u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", c.ctype)
			w.Header().Set("Content-Length", "1000")
			_, _ = io.WriteString(w, c.body)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		})
		sf := &streamFilter{}
		p, rec := streamProxy(t, u, gateway.SessionHooks{Filter: gateway.NewFilter(sf)}, c.mode)
		got, logged := broken(t, p, rec)
		assert.Equal(t, c.got, got, c.ctype)
		assert.Equal(t, errTruncated, logged, c.ctype)
		assert.Zero(t, sf.open.Load(), c.ctype)
	}
}
