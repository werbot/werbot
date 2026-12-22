package httpproxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// alive reports whether f still filters: it did not fail.
func alive(f *gateway.Filter) bool {
	_, err := f.Cell("", nil)
	return err == nil
}

// eventText is the querylog line e as JSON.
func eventText(t *testing.T, e any) string {
	t.Helper()
	b, err := json.Marshal(e)
	require.NoError(t, err)
	return string(b)
}

// An answer the output filter cannot read is refused whole, whoever asks, and
// the session goes on: the filter did not fail.
func TestOutputFilterUnreadable(t *testing.T) {
	const png = "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR" + testPAN
	typed := func(ctype string) map[string]string { return map[string]string{"Content-Type": ctype} }
	cases := []struct {
		name   string
		status int
		h      map[string]string
		body   string
		format string
	}{
		{"content encoding", 200, map[string]string{"Content-Type": "text/plain", "Content-Encoding": "gzip"}, testPAN, "gzip"},
		{"an image", 200, typed("image/png"), png, "image/png"},
		{"an archive", 200, typed("application/zip"), "PK\x03\x04" + testPAN, "application/zip"},
		{"binary without a type", 200, typed(""), png, "unknown"},
		{"a type without a name", 200, typed("; charset=utf-8"), testPAN, "unknown"},
		{"a part of a body", 206, typed("text/plain"), testPAN, "partial content"},
		{"several parts", 200, typed("multipart/mixed; boundary=b"), "--b\r\n\r\n" + testPAN + "\r\n--b--", "multipart/mixed"},
		{"an event stream", 200, typed("text/event-stream"), "data: " + testPAN + "\n\n", "text/event-stream"},
		{"grpc", 200, typed("application/grpc"), "\x00\x00\x00\x00\x10" + testPAN, "application/grpc"},
		{"grpc-web", 200, typed("application/grpc-web+proto"), "\x00\x00\x00\x00\x10" + testPAN, "application/grpc-web+proto"},
		{"text with NUL bytes", 200, typed("text/plain"), testPAN + "\x00", "text/plain"},
		{"text that is not UTF-8", 200, typed("text/html"), "caf\xe9 " + testPAN, "text/html"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.h["X-Upstream"] = "1"
			u := answering(t, c.status, c.h, c.body)
			r := get("/x")
			r.Header.Set("Accept-Encoding", "gzip")
			require.True(t, do(filterProxy(t, u, gateway.SessionHooks{}), r).Body.String() == c.body, "positive control: no filter")
			f := gateway.NewFilter(&panFilter{})
			for name, h := range filterSessions(f) {
				w := do(filterProxy(t, u, h), get("/x"))
				assert.NotContains(t, w.Body.String(), testPAN, name)
				assert.Equal(t, "werbot: response format "+c.format+" cannot be masked", refusedAnswerOf(t, w), name)
			}
			assert.True(t, alive(f), "the session goes on")
		})
	}
}

// JSON the filter could read in another way than its client is refused; for an
// agent with something to mask it is masked whole before.
func TestOutputFilterUnreadableJSON(t *testing.T) {
	const doc = `{"card":"` + testPAN + `"}`
	for name, body := range map[string]string{
		"cut off": doc[:20], "with a prefix": ")]}'\n" + doc, "a name twice": `{"card":"` + testPAN + `","card":"x"}`,
		"bad UTF-8": `{"card":"` + testPAN + "\xe9" + `"}`, "blank": " \n",
	} {
		t.Run(name, func(t *testing.T) {
			u := answering(t, http.StatusOK, map[string]string{"Content-Type": "application/json"}, body)
			f := gateway.NewFilter(&panFilter{})
			hooks := filterSessions(f)
			for _, who := range []string{"person", "agent"} {
				got := refusedAnswerOf(t, do(filterProxy(t, u, hooks[who]), get("/x")))
				assert.Equal(t, "werbot: response format application/json cannot be masked", got, who)
			}
			assert.NotContains(t, do(filterProxy(t, u, hooks["masked agent"]), get("/x")).Body.String(), testPAN)
			assert.True(t, alive(f), "the session goes on")
		})
	}
}

// An application that switches protocols on an ordinary request is refused under
// the filter, whatever the method; one that upgrades a HEAD request is refused
// to an agent with secret fields too.
func TestOutputFilterUpgradeUnasked(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		c, bw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		_, _ = bw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n" + testPAN)
		_ = bw.Flush()
		_ = c.Close()
	})
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		status := func(p *Proxy, upgrade bool) int {
			srv := httptest.NewServer(p)
			defer srv.Close()
			r, err := http.NewRequestWithContext(t.Context(), method, srv.URL+"/x", nil)
			require.NoError(t, err)
			if upgrade {
				r.Header.Set("Connection", "Upgrade")
				r.Header.Set("Upgrade", "websocket")
			}
			res, err := http.DefaultTransport.RoundTrip(r)
			require.NoError(t, err)
			_ = res.Body.Close()
			return res.StatusCode
		}
		require.Equal(t, http.StatusSwitchingProtocols, status(filterProxy(t, u, gateway.SessionHooks{}), true), "positive control: no filter")
		for name, h := range filterSessions(gateway.NewFilter(&panFilter{})) {
			p, rec := l3Proxy(t, u, "grafana", &policy{}, h, Config{AllowWebSocket: true})
			require.Equal(t, http.StatusBadGateway, status(p, false), method+" "+name)
			require.NoError(t, p.Close())
			assert.Contains(t, eventText(t, rec.Events()[0]), "werbot: response format websocket cannot be masked", method+" "+name)
		}
		// the same for the fields of a preset, without a filter
		p, _ := maskingProxy(t, u, agentHooks(nil))
		assert.Equal(t, http.StatusBadGateway, status(p, true), method+" of an agent with secret fields")
	}
}

// An answer past the buffer alone is refused and the session goes on, for an
// agent too whose limit is the buffer itself or more; a smaller limit of an
// agent has its own text. The bound itself passes.
func TestOutputFilterTooLarge(t *testing.T) {
	var size int
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		chunk := strings.Repeat("a", 1<<20)
		for left := size; left > 0; left -= len(chunk) { // no Content-Length
			_, _ = io.WriteString(w, chunk[:min(left, len(chunk))])
		}
	})
	limited := func(n int64) *gateway.AgentLimits { return &gateway.AgentLimits{MaxQueries: 1000, MaxResultBytes: n} }
	for _, c := range []struct {
		name   string
		limits *gateway.AgentLimits
		fits   int
		want   string
	}{
		{"person", nil, dbproxy.MaxFilterBuffer, bufferFullText},
		{"agent with a larger limit", limited(1 << 30), dbproxy.MaxFilterBuffer, bufferFullText},
		{"agent with the same limit", limited(dbproxy.MaxFilterBuffer), dbproxy.MaxFilterBuffer, "werbot: response exceeds agent limit of 67108864 bytes"},
		{"agent with a smaller limit", limited(1024), 1024, "werbot: response exceeds agent limit of 1024 bytes"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := gateway.NewFilter(&panFilter{})
			p := filterProxy(t, u, gateway.SessionHooks{Limits: c.limits, Filter: f})
			size = c.fits
			w := do(p, get("/x"))
			require.Equal(t, http.StatusOK, w.Code, "positive control: the bound itself")
			require.Equal(t, c.fits, w.Body.Len())
			size++
			assert.Equal(t, c.want, refusedAnswerOf(t, do(p, get("/x"))))
			assert.True(t, alive(f), "the session goes on")
			assert.Zero(t, p.answers.buffer.used.Load())
		})
	}
}

// An answer the filter made longer than the agent may get is refused.
func TestOutputFilterGrowth(t *testing.T) {
	f := gateway.NewFilter(growFilter{&panFilter{}})
	h := agentHooks(nil)
	h.Filter = f
	for body, status := range map[string]int{strings.Repeat("a", 512): http.StatusOK, strings.Repeat("a", 513): http.StatusBadGateway} {
		u := answering(t, http.StatusOK, map[string]string{"Content-Type": "text/plain"}, body)
		assert.Equal(t, status, do(filterProxy(t, u, h), get("/x")).Code)
	}
	assert.True(t, alive(f), "the session goes on")
}

// growFilter doubles every cell.
type growFilter struct{ *panFilter }

func (growFilter) Cell(_ string, v []byte) []byte { return append(v[:len(v):len(v)], v...) }

// A failure of the filter refuses the answer without its text or the module's
// and stays: no later body passes, and the session ends pii_filter_failed
// (gateway.TestSiteOutputFilter).
func TestOutputFilterFailure(t *testing.T) {
	for ctype, body := range map[string]string{"application/json": `{"card":"` + testPAN + `","x":"boom"}`, "text/plain": "boom " + testPAN} {
		answer := "fine"
		u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", ctype)
			_, _ = io.WriteString(w, answer)
		})
		sf := &panFilter{}
		for name, h := range filterSessions(nil) {
			h.Filter = gateway.NewFilter(sf)
			p := filterProxy(t, u, h)
			answer = `{"x":1}`
			require.Equal(t, answer, do(p, get("/x")).Body.String(), "positive control")
			answer = body
			w := do(p, get("/x"))
			assert.NotContains(t, w.Body.String(), testPAN, name)
			assert.Equal(t, "werbot: pii filter failed", refusedAnswerOf(t, w), name)
			calls := sf.json.Load() + sf.cell.Load()
			answer = `{"x":1}`
			assert.Equal(t, "werbot: pii filter failed", refusedAnswerOf(t, do(p, get("/x"))), name)
			assert.Equal(t, calls, sf.json.Load()+sf.cell.Load(), "the module is not asked again")
		}
	}
}
