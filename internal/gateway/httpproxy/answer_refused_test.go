package httpproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/gateway"
)

// refusedAnswerOf is the error of the 502 w, whose body and headers hold no secret.
func refusedAnswerOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	leaks(t, w.Body.String())
	assert.Empty(t, w.Header().Get("X-Upstream"), "nothing of the answer is passed on")
	return refusalOf(t, w, http.StatusBadGateway).Error
}

func TestAgentAnswerUnreadable(t *testing.T) {
	const doc = `{"password":"` + fieldSecret + `"}`
	utf16 := func(s string) string { return strings.Join(strings.Split(s, ""), "\x00") + "\x00" }
	cases := []struct {
		name   string
		status int
		h      map[string]string
		body   string
		format string
	}{
		{"content encoding", 200, map[string]string{"Content-Type": "application/json", "Content-Encoding": "gzip"}, doc, "gzip"},
		{"content encoding of an image", 200, map[string]string{"Content-Type": "image/png", "Content-Encoding": "br"}, doc, "br"},
		{"a type without a name", 200, map[string]string{"Content-Type": "; charset=utf-8"}, doc, "unknown"},
		{"a name that is too long", 200, map[string]string{"Content-Type": "text/plain", "Content-Encoding": strings.Repeat("x", 65)}, doc, "unknown"},
		{"a part of a body", 206, map[string]string{"Content-Type": "text/plain"}, doc[5:], "partial content"},
		{"several parts", 200, map[string]string{"Content-Type": "multipart/mixed; boundary=b"}, "--b\r\n\r\n" + doc + "\r\n--b--", "multipart/mixed"},
		{"text of two bytes a character", 200, map[string]string{"Content-Type": "text/plain"}, utf16(doc), "text/plain"},
		{"no type and no text", 200, map[string]string{"Content-Type": ""}, utf16(doc), "unknown"},
		{"grpc", 200, map[string]string{"Content-Type": "application/grpc+json"}, doc, "application/grpc+json"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.h["X-Upstream"] = "1"
			u := answering(t, c.status, c.h, c.body)
			p, _ := maskingProxy(t, u, gateway.SessionHooks{}) // positive control: a person
			r := get("/x")
			r.Header.Set("Accept-Encoding", "gzip")
			assert.True(t, do(p, r).Body.String() == c.body, "a person gets the original")

			p, rec := maskingProxy(t, u, agentHooks(nil))
			want := "werbot: response format " + c.format + " cannot be masked"
			assert.Equal(t, want, refusedAnswerOf(t, do(p, get("/x"))))
			e := lines(t, p, rec)[0]
			assert.Equal(t, [3]any{"allow", http.StatusBadGateway, want}, [3]any{e.Decision, e.Status, e.Error}, "the request did go out")
		})
	}
}

func TestAgentResponseTooLarge(t *testing.T) {
	doc := func(n int) string { return `{"a":"` + strings.Repeat("x", n-8) + `"}` }
	for _, length := range []string{"declared", "unknown"} {
		t.Run(length, func(t *testing.T) {
			var body string
			u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if length == "unknown" {
					_ = http.NewResponseController(w).Flush()
				} else {
					w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				}
				_, _ = io.WriteString(w, body)
			})
			p, _ := maskingProxy(t, u, agentHooks(nil))
			body = doc(1024) // positive control: the limit itself
			assert.Equal(t, body, do(p, get("/x")).Body.String())
			body = ""
			assert.Empty(t, do(p, get("/x")).Body.String())
			for _, n := range []int{1025, 2048} {
				body = doc(n)
				assert.Equal(t, "werbot: response exceeds agent limit of 1024 bytes", refusedAnswerOf(t, do(p, get("/x"))))
			}
			person, _ := maskingProxy(t, u, gateway.SessionHooks{})
			assert.Equal(t, body, do(person, get("/x")).Body.String())
		})
	}
}

// An answer without an end is refused at the limit, not read to its end.
func TestAgentAnswerWithoutEnd(t *testing.T) {
	cut := make(chan bool, 1)
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		chunk := []byte(strings.Repeat("1 ", 32<<10))
		var err error
		for range 1024 { // 64 MiB, so that a proxy that reads on ends too
			if _, err = w.Write(chunk); err != nil {
				break
			}
		}
		cut <- err != nil
	})
	p, _ := maskingProxy(t, u, agentHooks(nil))
	assert.Equal(t, "werbot: response exceeds agent limit of 1024 bytes", refusedAnswerOf(t, do(p, get("/x"))))
	assert.True(t, <-cut, "the proxy stopped reading")
}

// The frames of a WebSocket or a gRPC answer cannot be masked by field: an
// agent gets neither from an application with secret fields.
func TestAgentFramesRefused(t *testing.T) {
	ws := newUpstream(t, echoWS)
	dial := func(p *Proxy) int {
		srv, _ := wsFront(t, p)
		c, status, err := dialWS(t.Context(), wsURL(srv), nil)
		if err == nil {
			_ = c.CloseNow()
		}
		return status
	}
	person, _ := maskingProxy(t, ws, gateway.SessionHooks{})
	assert.Equal(t, http.StatusSwitchingProtocols, dial(person), "positive control: a person")
	plain, _ := l3Proxy(t, ws, "grafana", &policy{rule: allowAll}, agentHooks(hideSession), Config{AllowWebSocket: true})
	assert.Equal(t, http.StatusSwitchingProtocols, dial(plain), "positive control: no secret fields")
	p, rec := maskingProxy(t, ws, agentHooks(hideSession))
	assert.Equal(t, http.StatusBadGateway, dial(p))
	assert.Equal(t, "werbot: response format websocket cannot be masked", lines(t, p, rec)[0].Error)

	const frames = "\x00\x00\x00\x00\x02{}"
	grpc := answering(t, http.StatusOK, map[string]string{"Content-Type": "application/grpc"}, frames)
	plain, _ = l3Proxy(t, grpc, "grafana", &policy{rule: allowAll}, agentHooks(hideSession), Config{})
	assert.Equal(t, frames, do(plain, get("/x")).Body.String(), "positive control: no secret fields")
}
