package httpproxy

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

const event, wantEvent = `{"card":"` + testPAN + `","n":1}` + "\n", `{"card":"[pan]","n":1}` + "\n"

// streamFilter is a panFilter with streams: a stream passes on whole lines and
// holds the rest until Close.
type streamFilter struct {
	panFilter
	open atomic.Int64 // the streams that are not closed
}

func (f *streamFilter) Stream(dst io.Writer) io.WriteCloser {
	f.open.Add(1)
	return &lineStream{f: f, dst: dst}
}

type lineStream struct {
	f    *streamFilter
	dst  io.Writer
	held []byte
}

func (s *lineStream) Write(p []byte) (int, error) {
	s.held = append(s.held, p...)
	n := bytes.LastIndexByte(s.held, '\n') + 1
	_, err := s.dst.Write(s.f.Cell("", s.held[:n]))
	s.held = s.held[n:]
	return len(p), err
}

func (s *lineStream) Close() error {
	s.f.open.Add(-1)
	_, err := s.dst.Write(s.f.Cell("", s.held))
	return err
}

// streamProxy is a proxy to u for a session with hooks h, whose answers stream
// as mode says. Its querylog does not pass the filter, which drops every line
// once it failed.
func streamProxy(t *testing.T, u *upstream, h gateway.SessionHooks, mode StreamMode) (*Proxy, *connectortest.MemRecording) {
	t.Helper()
	p, rec := l3Proxy(t, u, "", &policy{rule: allowAll}, h, Config{Stream: func(*http.Response) StreamMode { return mode }})
	p.guard.Close()
	p.guard = siteGuard(&gateway.Session{Recording: rec}, gateway.SessionHooks{}, "")
	return p, rec
}

// flushing is an upstream of content type ctype that sends each of parts as it
// receives them, until parts is closed or the request ends.
func flushing(t *testing.T, ctype string, parts <-chan string) *upstream {
	t.Helper()
	return newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Trailer", "X-Sum")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for {
			select {
			case part, ok := <-parts:
				if !ok {
					w.Header().Set("X-Sum", testPAN)
					return
				}
				_, _ = io.WriteString(w, part)
				w.(http.Flusher).Flush()
			case <-r.Context().Done(): // a test that failed does not hang
				return
			}
		}
	})
}

// fetch starts a GET of p behind a real server.
func fetch(t *testing.T, p *Proxy) (*http.Response, error) {
	t.Helper()
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	client := &http.Client{Timeout: 10 * time.Second} // an answer that is held back fails the test
	return client.Get(srv.URL + "/x")
}

// open is fetch of an answer that begins.
func open(t *testing.T, p *Proxy) *http.Response {
	t.Helper()
	res, err := fetch(t, p)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, res.StatusCode)
	return res
}

// Under an answer mask a streamed answer reaches the client part by part, each
// one filtered, while the application still sends; the rest comes at its end.
func TestStreamFiltered(t *testing.T) {
	for _, c := range []struct {
		name, ctype string
		mode        StreamMode
		parts, want [3]string
	}{
		{"lines", "application/json", StreamLines, [3]string{event, "\r\n" + event, strings.TrimSpace(event)},
			[3]string{wantEvent, "\r\n" + wantEvent, strings.TrimSpace(wantEvent)}},
		{"text", "text/plain", StreamText, [3]string{"a " + testPAN + "\n" + testPAN[:8], testPAN[8:] + "\n", "end " + testPAN},
			[3]string{"a [pan]\n", "[pan]\n", "end [pan]"}},
	} {
		run := func(t *testing.T, h gateway.SessionHooks, want [3]string) {
			parts := make(chan string, 1)
			p, rec := streamProxy(t, flushing(t, c.ctype, parts), h, c.mode)
			res := open(t, p)
			defer func() { _ = res.Body.Close() }()
			for i, part := range c.parts {
				parts <- part
				if i == 2 {
					close(parts)
				}
				got := make([]byte, len(want[i]))
				_, err := io.ReadFull(res.Body, got)
				require.NoError(t, err)
				assert.Equal(t, want[i], string(got))
			}
			rest, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			assert.Empty(t, rest)
			assert.Empty(t, res.Header.Get("Content-Length"))
			if h.Filter != nil {
				assert.Empty(t, res.Trailer.Get("X-Sum"), "trailers are not filtered")
				assert.Zero(t, p.answers.buffer.used.Load(), "the buffer is given back")
			}
			assert.Empty(t, lines(t, p, rec)[0].Error)
		}
		t.Run(c.name, func(t *testing.T) {
			run(t, gateway.SessionHooks{}, c.parts) // positive control: no filter
			sf := &streamFilter{}
			for name, h := range filterSessions(gateway.NewFilter(sf)) {
				if c.mode == StreamText && h.Mask != nil {
					continue // TestStreamOfMaskedAgent
				}
				t.Run(name, func(t *testing.T) { run(t, h, c.want) })
			}
			assert.Zero(t, sf.open.Load(), "every stream of the filter is closed")
		})
	}
}

// broken reads the answer of p, which must break before its end, and returns
// what came of it and the error of its querylog line.
func broken(t *testing.T, p *Proxy, rec *connectortest.MemRecording) (got, logged string) {
	t.Helper()
	var b []byte
	res, err := fetch(t, p)
	if err == nil { // else it broke before its headers were flushed
		defer func() { _ = res.Body.Close() }()
		b, err = io.ReadAll(res.Body)
	}
	require.Error(t, err, "the client sees the break")
	return string(b), lines(t, p, rec)[0].Error
}

// A streamed answer ends with an error at the first part that cannot be passed
// on; what came before it stays, and the querylog says why.
func TestStreamBreaks(t *testing.T) {
	long := `{"a":"` + strings.Repeat("x", maxStreamLine-len(`{"a":""}`+"\n")) + `"}` + "\n"
	for _, c := range []struct {
		name, ctype string
		mode        StreamMode
		body, got   string
		err         string
	}{
		{"a line too long", "application/json", StreamLines, event + " " + long, wantEvent, "werbot: response line exceeds 1 MiB"},
		{"a line that is no JSON", "application/json", StreamLines, event + `{"card":` + testPAN + "\n" + event, wantEvent,
			"werbot: response format application/json cannot be masked"},
		{"a line the filter fails on", "application/json", StreamLines, event + `{"a":"boom"}` + "\n" + event, wantEvent, "werbot: pii filter failed"},
		{"a cut last line", "application/json", StreamLines, event + `{"card":"` + testPAN, wantEvent,
			"werbot: response format application/json cannot be masked"},
		{"another encoding", "text/plain", StreamText, "4\x001\x001\x001\x00", "", "werbot: response format text/plain cannot be masked"},
		{"a tail the filter fails on", "text/plain", StreamText, testPAN + "\nboom", "[pan]\n", "werbot: pii filter failed"},
		{"text the filter fails on", "text/plain", StreamText, testPAN + " boom\n", "", "werbot: pii filter failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := answering(t, http.StatusOK, map[string]string{"Content-Type": c.ctype}, c.body)
			sf := &streamFilter{}
			p, rec := streamProxy(t, u, gateway.SessionHooks{Filter: gateway.NewFilter(sf)}, c.mode)
			got, logged := broken(t, p, rec)
			assert.Equal(t, c.got, got)
			assert.Equal(t, c.err, logged)
			if !strings.HasSuffix(c.err, "filter failed") { // no method of a failed filter runs
				assert.Zero(t, sf.open.Load(), "the stream of the filter is closed")
			}
		})
	}
	u := answering(t, http.StatusOK, map[string]string{"Content-Type": "application/json"}, long)
	p, _ := streamProxy(t, u, gateway.SessionHooks{Filter: gateway.NewFilter(&streamFilter{})}, StreamLines)
	assert.True(t, do(p, get("/x")).Body.String() == long, "positive control: the longest line passes")
}

// An answer of another type than its mode reads is refused as a whole, without
// waiting for its end, and passes as it is without a filter.
func TestStreamForeignTypeRefused(t *testing.T) {
	for _, c := range []struct {
		ctype string
		mode  StreamMode
	}{{"application/vnd.example.protobuf", StreamLines}, {"text/plain", StreamLines}, {"application/json", StreamText}, {"application/octet-stream", StreamText}} {
		u := answering(t, http.StatusOK, map[string]string{"Content-Type": c.ctype}, testPAN)
		p, _ := streamProxy(t, u, gateway.SessionHooks{}, c.mode)
		require.Equal(t, testPAN, do(p, get("/x")).Body.String(), "positive control: no filter")
		p, _ = streamProxy(t, u, gateway.SessionHooks{Filter: gateway.NewFilter(&streamFilter{})}, c.mode)
		b := refusalOf(t, do(p, get("/x")), http.StatusBadGateway)
		assert.Equal(t, "werbot: response format "+c.ctype+" cannot be masked", b.Error)
	}
}

// Config.Stream is asked only for an answer that would be masked, and an answer
// it does not stream is held whole as without it.
func TestStreamAskedUnderMask(t *testing.T) {
	u := answering(t, http.StatusOK, map[string]string{"Content-Type": "application/json"}, event)
	asked := 0
	cfg := Config{Stream: func(resp *http.Response) StreamMode {
		asked++
		assert.Equal(t, "/x", resp.Request.URL.Path)
		return StreamNone
	}}
	p, _ := l3Proxy(t, u, "", &policy{rule: allowAll}, gateway.SessionHooks{}, cfg)
	require.Equal(t, event, do(p, get("/x")).Body.String())
	assert.Zero(t, asked)
	p, _ = l3Proxy(t, u, "", &policy{rule: allowAll}, gateway.SessionHooks{Filter: gateway.NewFilter(&streamFilter{})}, cfg)
	w := do(p, get("/x"))
	assert.Equal(t, wantEvent, w.Body.String())
	assert.Equal(t, 1, asked)
	assert.NotEmpty(t, w.Header().Get("Content-Length"), "it was held whole")
}

// An agent's lines are masked one by one. A text whose secrets the mask must
// find in the whole of it is held, although it asks to be streamed.
func TestStreamOfMaskedAgent(t *testing.T) {
	line := `{"auth":"` + sessionSecret + `"}` + "\n"
	u := answering(t, http.StatusOK, map[string]string{"Content-Type": "application/json"}, line+line)
	p, _ := streamProxy(t, u, agentHooks(hideSession), StreamLines)
	w := do(p, get("/x"))
	assert.True(t, w.Body.String() == strings.Repeat(`{"auth":"[masked]"}`+"\n", 2), "both lines are masked")
	assert.Empty(t, w.Header().Get("Content-Length"), "it was streamed")

	u = answering(t, http.StatusOK, map[string]string{"Content-Type": "text/plain"}, "a "+sessionSecret+"\n")
	p, _ = streamProxy(t, u, agentHooks(hideSession), StreamText)
	w = do(p, get("/x"))
	assert.True(t, w.Body.String() == "a [masked]\n", "the text is masked")
	assert.Equal(t, "11", w.Header().Get("Content-Length"), "it was held whole")
}

// The limit of an agent holds for the whole of a streamed answer, and the
// buffer of the session for what a stream holds.
func TestStreamLimits(t *testing.T) {
	n := 1024/len(event) + 1
	u := answering(t, http.StatusOK, map[string]string{"Content-Type": "application/json"}, strings.Repeat(event, 2*n))
	h := agentHooks(nil)
	h.Filter = gateway.NewFilter(&streamFilter{})
	p, rec := streamProxy(t, u, h, StreamLines)
	got, logged := broken(t, p, rec)
	assert.LessOrEqual(t, len(got), 1024)
	assert.Equal(t, 0, len(got)%len(wantEvent), "whole lines")
	assert.NotEmpty(t, got)
	assert.Equal(t, "werbot: response exceeds agent limit of 1024 bytes", logged)

	h = gateway.SessionHooks{Filter: h.Filter}
	p, rec = streamProxy(t, u, h, StreamLines)
	require.True(t, p.answers.buffer.take(dbproxy.MaxFilterBuffer-int64(len(event))+1))
	got, logged = broken(t, p, rec)
	assert.Empty(t, got)
	assert.Equal(t, string(errBufferFull), logged)
	p, _ = streamProxy(t, u, h, StreamLines)
	require.True(t, p.answers.buffer.take(dbproxy.MaxFilterBuffer-int64(len(event))))
	assert.Equal(t, strings.Repeat(wantEvent, 2*n), do(p, get("/x")).Body.String(), "positive control: one line at a time fits")
}
