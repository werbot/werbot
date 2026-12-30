package httpproxy

import (
	"bytes"
	"io"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// soloFilter keeps state without a lock, as a module may, and notes calls that
// overlap, those for querylog lines too. It panics on "boom".
type soloFilter struct {
	busy    atomic.Bool
	overlap atomic.Bool
	calls   int
}

func (*soloFilter) Stream(io.Writer) io.WriteCloser { panic("not a stream") }

func (f *soloFilter) Cell(_ string, v []byte) []byte {
	if !f.busy.CompareAndSwap(false, true) {
		f.overlap.Store(true)
	}
	defer f.busy.Store(false)
	f.calls++
	for range 50 {
		runtime.Gosched() // lets another call in
	}
	if bytes.Contains(v, []byte("boom")) {
		panic("filter panicked")
	}
	return v
}

func (f *soloFilter) JSON(v []byte) ([]byte, error) { return f.Cell("", v), nil }

// The answers of parallel requests and their querylog lines pass the session's
// filter one call after another (Ruling T7b-f2), and a panic of the filter does not hold up the rest.
func TestOutputFilterSerial(t *testing.T) {
	const requests = 32
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if ct := r.URL.Query().Get("type"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		_, _ = io.WriteString(w, map[string]string{"/text": "text", "/1": "1", "/boom": "boom"}[r.URL.Path])
	})
	for name, h := range filterSessions(nil) {
		sf := &soloFilter{}
		h.Filter = gateway.NewFilter(sf)
		p := filterProxy(t, u, h)
		var wg sync.WaitGroup
		for i := range requests {
			path := "/text?type=text/plain"
			if i%2 == 0 {
				path = "/1?type=application/json"
			}
			wg.Go(func() { assert.Equal(t, http.StatusOK, do(p, get(path)).Code, name) })
		}
		wg.Wait()
		require.NoError(t, p.Close()) // the lines are written
		assert.False(t, sf.overlap.Load(), "two calls at a time: "+name)
		assert.Equal(t, 2*requests, sf.calls, "each answer and its line: "+name)

		h.Filter = gateway.NewFilter(&soloFilter{})
		p = filterProxy(t, u, h)
		for range 8 {
			wg.Go(func() {
				assert.Equal(t, "werbot: pii filter failed", refusedAnswerOf(t, do(p, get("/boom?type=text/plain"))), name)
			})
		}
		wg.Wait()
		require.Equal(t, "werbot: pii filter failed", refusedAnswerOf(t, do(p, get("/text?type=text/plain"))), "the lock is free: "+name)
	}
}
