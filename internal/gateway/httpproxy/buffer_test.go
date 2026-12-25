package httpproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

const bufferFullText = "werbot: response exceeds the output filter buffer"

// leave leaves n bytes of the buffer of p free and returns the bytes that its
// answers have.
func leave(t *testing.T, p *Proxy, n int64) (has func() int64) {
	t.Helper()
	taken := dbproxy.MaxFilterBuffer - n
	require.True(t, p.answers.buffer.take(taken))
	return func() int64 { return p.answers.buffer.used.Load() - taken }
}

// slowClients are clients that take no byte of a body until free is closed. They
// count the bytes that wait for them.
type slowClients struct {
	free    chan struct{}
	settled chan struct{} // one value per request that waits or is refused
	now     atomic.Int64
}

// slowClient is one of them.
type slowClient struct {
	*httptest.ResponseRecorder
	all *slowClients
}

func (c slowClient) Write(p []byte) (int, error) {
	if c.Code == http.StatusOK {
		c.all.now.Add(int64(len(p)))
		c.all.settled <- struct{}{}
		<-c.all.free
	}
	return c.ResponseRecorder.Write(p)
}

// sizedText is an upstream that answers with size bytes of text, whose length it
// declares or not.
func sizedText(t *testing.T, size int, declared bool) *upstream {
	return newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		if declared {
			w.Header().Set("Content-Length", strconv.Itoa(size))
		} else {
			_ = http.NewResponseController(w).Flush()
		}
		_, _ = io.WriteString(w, strings.Repeat("a", size))
	})
}

// The answers a session holds at once share its buffer: those that fit pass, the
// others are refused without a wait, and the buffer is empty at the end. A
// session with an output filter and an agent with output masking only are alike.
func TestAnswerBufferShared(t *testing.T) {
	const size, fit, requests = 1024, 4, 16
	sessions := filterSessions(gateway.NewFilter(&panFilter{}))
	sessions["masked agent without a filter"] = agentHooks(hideSession)
	for name, h := range sessions {
		for _, declared := range []bool{true, false} {
			t.Run(name+" declared "+strconv.FormatBool(declared), func(t *testing.T) {
				p := filterProxy(t, sizedText(t, size, declared), h)
				has := leave(t, p, fit*size+size/2)
				clients := &slowClients{free: make(chan struct{}), settled: make(chan struct{}, requests)}
				var passed, refused atomic.Int64
				var wg sync.WaitGroup
				for i := range requests {
					wg.Go(func() {
						w := slowClient{httptest.NewRecorder(), clients}
						p.ServeHTTP(w, get("/x"))
						switch {
						case w.Code == http.StatusOK && w.Body.Len() == size:
							passed.Add(1)
						case w.Code != http.StatusOK:
							assert.Contains(t, w.Body.String(), bufferFullText)
							refused.Add(1)
							clients.settled <- struct{}{}
						}
					})
					if i < fit { // one after the other; what is left is too small for any of the rest
						<-clients.settled
					}
				}
				for range requests - fit {
					<-clients.settled
				}
				assert.Equal(t, [2]int64{fit * size, fit * size}, [2]int64{clients.now.Load(), has()}, "the buffer counts what the session holds")
				close(clients.free)
				wg.Wait()
				assert.Equal(t, int64(fit), passed.Load())
				assert.Equal(t, int64(requests-fit), refused.Load())
				assert.Zero(t, has(), "all is given back")
				assert.Equal(t, http.StatusOK, do(p, get("/x")).Code, "there is room again")
			})
		}
	}
}

// take and give back never pass the bound while goroutines race for it.
func TestAnswerBufferTake(t *testing.T) {
	var b answerBuffer
	require.False(t, b.take(dbproxy.MaxFilterBuffer+1))
	require.False(t, b.take(noLimit))
	require.True(t, b.take(dbproxy.MaxFilterBuffer), "positive control: the bound itself")
	require.False(t, b.take(noLimit), "nor does the sum run over")
	require.True(t, b.take(-dbproxy.MaxFilterBuffer))
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			n := int64(dbproxy.MaxFilterBuffer/4 - i)
			for range 2000 {
				if b.take(n) {
					if b.used.Load() > dbproxy.MaxFilterBuffer {
						t.Error("past the buffer")
					}
					b.take(-n)
				}
			}
		})
	}
	wg.Wait()
	assert.Zero(t, b.used.Load())
}

// stuckWriter is a client that notes what the buffer holds while it gets the
// body, then fails or panics.
type stuckWriter struct {
	*httptest.ResponseRecorder
	has    func() int64
	seen   int64
	onHead bool // panic at the status, as net/http does for one it cannot send
}

func (w *stuckWriter) WriteHeader(code int) {
	if w.onHead {
		panic("invalid status")
	}
	w.ResponseRecorder.WriteHeader(code)
}

func (w *stuckWriter) Write([]byte) (int, error) {
	w.seen = w.has()
	return 0, errors.New("the client left")
}

// However a request ends, its answer gives its part of the buffer back; until
// then it holds it, also while it is sent.
func TestAnswerBufferReleased(t *testing.T) {
	const size = 512
	body := strings.Repeat("a", size)
	reading := make(chan struct{})
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		switch r.URL.Path {
		case "/binary":
			w.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(w, "\x89PNG\r\n\x1a\n")
		case "/nul":
			_, _ = io.WriteString(w, "\x00")
		case "/boom":
			_, _ = io.WriteString(w, "boom")
			return
		case "/large":
			_, _ = io.WriteString(w, body+body+body)
			return
		case "/cut":
			w.Header().Set("Content-Length", strconv.Itoa(2*size))
		case "/hang":
			_, _ = io.WriteString(w, body)
			_ = http.NewResponseController(w).Flush()
			reading <- struct{}{}
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, body)
	})
	proxy := func() (*Proxy, func() int64) {
		h := agentHooks(nil)
		h.Filter = gateway.NewFilter(&panFilter{})
		p := filterProxy(t, u, h)
		return p, leave(t, p, 4*size)
	}
	for path, status := range map[string]int{"/ok": 200, "/binary": 502, "/nul": 502, "/boom": 502, "/large": 502, "/cut": 502} {
		p, has := proxy()
		assert.Equal(t, status, do(p, get(path)).Code, path)
		assert.Zero(t, has(), path)
	}
	t.Run("the client leaves while the answer is sent", func(t *testing.T) {
		p, has := proxy()
		w := &stuckWriter{ResponseRecorder: httptest.NewRecorder(), has: has}
		p.ServeHTTP(w, get("/ok"))
		assert.Equal(t, int64(size), w.seen, "held while it is sent")
		assert.Zero(t, has())
	})
	t.Run("the server panics", func(t *testing.T) {
		p, has := proxy()
		assert.Panics(t, func() {
			p.ServeHTTP(&stuckWriter{ResponseRecorder: httptest.NewRecorder(), has: has, onHead: true}, get("/ok"))
		})
		assert.Zero(t, has())
	})
	t.Run("the request or the session ends while the answer is read", func(t *testing.T) {
		p, has := proxy()
		ctx, cancel := context.WithCancel(t.Context()) // the pipeline cancels it when the session ends
		done := make(chan struct{})
		go func() { defer close(done); do(p, get("/hang").WithContext(ctx)) }()
		<-reading
		require.Eventually(t, func() bool { return has() == size }, 5*time.Second, time.Millisecond, "what was read is held")
		cancel()
		<-done
		require.NoError(t, p.Close())
		assert.Zero(t, has())
	})
}

// A declared length that does not fit is refused before the body is read.
func TestAnswerBufferDeclared(t *testing.T) {
	left := make(chan struct{})
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", r.URL.Query().Get("n"))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done() // the body never comes
		left <- struct{}{}
	})
	ask := func(h gateway.SessionHooks, n int64) string {
		p := filterProxy(t, u, h)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second) // for a proxy that waits for the body
		defer cancel()
		w := do(p, get("/x?n="+strconv.FormatInt(n, 10)).WithContext(ctx))
		<-left
		assert.Zero(t, leave(t, p, 0)())
		return refusedAnswerOf(t, w)
	}
	for name, h := range filterSessions(gateway.NewFilter(&panFilter{})) {
		want := bufferFullText
		if h.Limits != nil {
			want = "werbot: response exceeds agent limit of 1024 bytes"
		}
		assert.Equal(t, want, ask(h, dbproxy.MaxFilterBuffer+1), name)
		assert.Equal(t, want, ask(h, noLimit), name)
	}
}

// An answer counts what arrived of it, not the length it declares: a slow one as
// large as the whole buffer leaves room for the others.
func TestAnswerBufferSlow(t *testing.T) {
	const size = 512
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		if r.URL.Path == "/slow" {
			w.Header().Set("Content-Length", strconv.Itoa(dbproxy.MaxFilterBuffer))
		}
		_, _ = io.WriteString(w, strings.Repeat("a", size))
		if r.URL.Path == "/slow" {
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		}
	})
	p := filterProxy(t, u, gateway.SessionHooks{Filter: gateway.NewFilter(&panFilter{})})
	has := leave(t, p, dbproxy.MaxFilterBuffer)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); do(p, get("/slow").WithContext(ctx)) }()
	assert.Eventually(t, func() bool { return has() == size }, 5*time.Second, time.Millisecond, "what arrived")
	assert.Equal(t, http.StatusOK, do(p, get("/x")).Code, "another answer passes meanwhile")
	cancel()
	<-done
	assert.Zero(t, has())
}

// An answer that the filter made longer than the buffer has room is refused.
func TestAnswerBufferGrowth(t *testing.T) {
	u := answering(t, http.StatusOK, map[string]string{"Content-Type": "text/plain"}, strings.Repeat("a", 512))
	for room, status := range map[int64]int{1024: http.StatusOK, 1023: http.StatusBadGateway} {
		p := filterProxy(t, u, gateway.SessionHooks{Filter: gateway.NewFilter(growFilter{&panFilter{}})})
		has := leave(t, p, room)
		assert.Equal(t, status, do(p, get("/x")).Code)
		assert.Zero(t, has())
	}
}
