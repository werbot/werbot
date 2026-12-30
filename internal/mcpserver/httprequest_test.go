package mcpserver

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHTTPRequestOverStream: the application gets the request as the agent
// wrote it, without a header of an HTTP client.
func TestHTTPRequestOverStream(t *testing.T) {
	a := siteAPI(t)
	up := newSite(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Set-Cookie", "sid=rt-k2-secret")
		w.Header().Set("X-Internal", "rt-k2-secret")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":1}`)
	})
	cs, b := siteServer(t, a, up.dial)

	const body = `{"name":"x"}`
	res := callTool(t, cs, "http_request", siteArgs(map[string]any{"method": "POST", "path": "/x%2Fy?a=1", "query": map[string]any{"b": "2 3"},
		"headers": map[string]any{"accept": "application/json"}, "body": body}))
	assert.Equal(t, HTTPOutput{Status: "ok", HTTPStatus: 201, Body: `{"id":1}`,
		Headers: map[string]string{"Content-Type": "application/json", "Content-Length": "8", "ETag": `"v1"`}}, decode[HTTPOutput](t, res))
	assertHidden(t, res, "rt-k2-secret")
	assert.Equal(t, "ok", lastStatus(t, a))

	httpRequest(t, cs, map[string]any{"method": "PUT", "body": "plain"})
	httpRequest(t, cs, map[string]any{"method": "PUT", "body": "{}", "headers": map[string]any{"content-type": "application/merge-patch+json"}})
	httpRequest(t, cs, nil)
	reqs := up.seen()
	require.Len(t, reqs, 4)
	got := reqs[0]
	assert.Equal(t, siteRequest{"POST", "/x%2Fy?a=1&b=2+3", "cloud", body, got.header, false, int64(len(body)), nil}, got)
	assert.Equal(t, "application/json", got.header.Get("Accept"))
	assert.Empty(t, reqs[3].header, "the call adds no header")
	types := []string{}
	for _, r := range reqs {
		types = append(types, r.header.Get("Content-Type"))
	}
	assert.Equal(t, []string{"application/json", "text/plain; charset=utf-8", "application/merge-patch+json", ""}, types)
	_, dials := b.seen()
	assert.Equal(t, []string{"cloud"}, dials)
}

// TestHTTPRequestNoBody: a request without a body says so, whatever its method.
func TestHTTPRequestNoBody(t *testing.T) {
	up := newSite(t, func(http.ResponseWriter, *http.Request) {})
	cs, _ := siteServer(t, siteAPI(t), up.dial)
	for i, method := range []string{"GET", "HEAD", "DELETE", "OPTIONS", "POST", "PUT", "PATCH", "PROPFIND"} {
		httpRequest(t, cs, map[string]any{"method": method})
		got := up.seen()[i]
		assert.Equal(t, []any{method, int64(0), ""}, []any{got.method, got.length, got.header.Get("Content-Type")})
		assert.Empty(t, got.encoding, method)
	}
}

// TestHTTPRequestResultBounded: a header value over 8 KiB is left out and the
// text of the gateway is cut; the result says both.
func TestHTTPRequestResultBounded(t *testing.T) {
	const left = "header Location is left out: it is over 8 KiB"
	for _, tc := range []struct {
		size int
		want string
	}{{8 << 10, ""}, {8<<10 + 1, left}, {900 << 10, left}} {
		location := "/" + strings.Repeat("a", tc.size-1)
		cs, _ := siteServer(t, siteAPI(t), newSite(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", location)
			w.Header().Set("ETag", "e")
			w.WriteHeader(http.StatusFound)
		}).dial)
		out := httpRequest(t, cs, nil)
		assert.Equal(t, []any{"ok", 302, tc.want, tc.want != "", "e"}, []any{out.Status, out.HTTPStatus, out.Message, out.Truncated, out.Headers["ETag"]})
		assert.True(t, tc.want != "" || out.Headers["Location"] == location, "a value of 8 KiB passes")
		assert.LessOrEqual(t, len(out.Headers["Location"]), 8<<10)
	}

	text := "werbot: x" + strings.Repeat("é", 20<<10)
	cs, _ := siteServer(t, siteAPI(t), newSite(t, func(w http.ResponseWriter, _ *http.Request) { refuseHTTP(w, text) }).dial)
	out := httpRequest(t, cs, nil)
	assert.Equal(t, "denied", out.Status)
	assert.Equal(t, text, out.Body)
	assert.LessOrEqual(t, len(out.Message), 1100)
	assert.True(t, strings.HasPrefix(out.Message, "werbot: xé") && strings.HasSuffix(out.Message, "é [cut]"))

	cs, _ = siteServer(t, siteAPI(t), answering(t, func(c net.Conn) { _, _ = io.WriteString(c, strings.Repeat("x", 500<<10)+"\r\n") }))
	assert.LessOrEqual(t, len(errText(t, callTool(t, cs, "http_request", siteArgs(nil)))), 1300, "an answer that is no HTTP")
}

func TestHTTPRequestAnswerBody(t *testing.T) {
	binary := append([]byte("\x89PNG"), make([]byte, 80<<10)...)
	for name, tc := range map[string]struct {
		body      string
		want      string // the text; "": base64
		truncated bool
	}{
		"empty":        {"", "", false},
		"at the limit": {strings.Repeat("a", MaxOutput), strings.Repeat("a", MaxOutput), false},
		"over":         {strings.Repeat("a", MaxOutput+1), strings.Repeat("a", MaxOutput), true},
		"cut rune":     {"a" + strings.Repeat("é", MaxOutput/2), "a" + strings.Repeat("é", MaxOutput/2-1), true},
		"binary":       {string(binary), "", true},
	} {
		t.Run(name, func(t *testing.T) {
			up := newSite(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, tc.body) })
			cs, _ := siteServer(t, siteAPI(t), up.dial)
			out := httpRequest(t, cs, nil)
			assert.Equal(t, "ok", out.Status)
			assert.Equal(t, tc.truncated, out.Truncated)
			assert.Equal(t, len(tc.want), len(out.Body))
			assert.True(t, out.Body == tc.want && utf8.ValidString(out.Body))
			if name == "binary" {
				assert.Equal(t, base64.StdEncoding.EncodeToString(binary[:MaxOutput]), out.BodyBase64)
			} else {
				assert.Empty(t, out.BodyBase64)
			}
		})
	}
}

// TestHTTPRequestRedirect: a redirect is the answer; the next request is the
// agent's own call, which the policy decides.
func TestHTTPRequestRedirect(t *testing.T) {
	up := newSite(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/next", http.StatusFound) })
	cs, b := siteServer(t, siteAPI(t), up.dial)
	out := httpRequest(t, cs, nil)
	assert.Equal(t, []any{"ok", 302, "/next"}, []any{out.Status, out.HTTPStatus, out.Headers["Location"]})
	assert.Len(t, up.seen(), 1)
	_, dials := b.seen()
	assert.Len(t, dials, 1)
}

// TestHTTPRequestInformational: an answer of the 1xx kind precedes the
// answer; a protocol switch is refused.
func TestHTTPRequestInformational(t *testing.T) {
	a := siteAPI(t)
	cs, _ := siteServer(t, a, answering(t, func(c net.Conn) {
		_, _ = io.WriteString(c, "HTTP/1.1 103 Early Hints\r\nLink: </a>\r\n\r\nHTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nhi")
	}))
	assert.Equal(t, HTTPOutput{Status: "ok", HTTPStatus: 200, Body: "hi", Headers: map[string]string{"Content-Length": "2"}}, httpRequest(t, cs, nil))

	cs, _ = siteServer(t, a, answering(t, func(c net.Conn) {
		_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: x\r\nConnection: Upgrade\r\n\r\n")
	}))
	assert.Equal(t, HTTPOutput{Status: "error", HTTPStatus: 101, Message: "upgrade responses are not supported"}, httpRequest(t, cs, nil))
	assert.Equal(t, "error", lastStatus(t, a))
}

// TestHTTPRequestEarlyAnswer: the gateway may refuse before it reads the
// body; its answer is the result, not the write that failed.
func TestHTTPRequestEarlyAnswer(t *testing.T) {
	cs, _ := siteServer(t, siteAPI(t), answering(t, func(c net.Conn) {
		const refusal = `{"error":"werbot: request denied: no","classes":["write"]}`
		_, _ = io.WriteString(c, "HTTP/1.1 403 Forbidden\r\nWerbot-Answer: gateway\r\nContent-Length: "+strconv.Itoa(len(refusal))+"\r\n\r\n"+refusal)
	}))
	for range 20 {
		out := httpRequest(t, cs, map[string]any{"method": "POST", "body": strings.Repeat("b", MaxRequestBody)})
		require.Equal(t, []string{"denied", "werbot: request denied: no"}, []string{out.Status, out.Message})
	}
}

// refusedRead is a stream the gateway refused after it opened (remote /mcp).
type refusedRead struct {
	net.Conn
	text Refusal
}

func (c refusedRead) Read([]byte) (int, error) { return 0, c.text }

func TestHTTPRequestStreamRefused(t *testing.T) {
	for text, want := range map[Refusal]string{"Access denied": "denied", "Agent limit exceeded": "error"} {
		for name, dial := range map[string]func(context.Context) (net.Conn, error){
			"dial": func(context.Context) (net.Conn, error) { return nil, text },
			"read": func(context.Context) (net.Conn, error) { c, _ := net.Pipe(); return refusedRead{c, text}, nil },
		} {
			a := siteAPI(t)
			cs, _ := siteServer(t, a, dial)
			assert.Equal(t, HTTPOutput{Status: want, Message: string(text)}, httpRequest(t, cs, nil), name)
			assert.Equal(t, want, lastStatus(t, a), name)
		}
	}
	cs, _ := siteServer(t, siteAPI(t), func(context.Context) (net.Conn, error) { return nil, errors.New("no route") })
	assert.Equal(t, "no route", errText(t, callTool(t, cs, "http_request", siteArgs(nil))))
	cs, _ = siteServer(t, siteAPI(t), answering(t, func(net.Conn) {}))
	assert.Contains(t, errText(t, callTool(t, cs, "http_request", siteArgs(nil))), "the request may have reached the application")
}

// TestHTTPRequestEndlessHeads: what is read before the answer is bounded.
func TestHTTPRequestEndlessHeads(t *testing.T) {
	sent := 0
	done := make(chan struct{})
	cs, _ := siteServer(t, siteAPI(t), answering(t, func(c net.Conn) {
		defer close(done)
		for sent < 4*maxAnswer {
			n, err := io.WriteString(c, "HTTP/1.1 103 Early Hints\r\nLink: "+strings.Repeat("a", 1000)+"\r\n\r\n")
			if err != nil {
				return
			}
			sent += n
		}
	}))
	assert.Contains(t, errText(t, callTool(t, cs, "http_request", siteArgs(nil))), "no answer: ")
	<-done
	assert.LessOrEqual(t, sent, maxAnswer+4096)
}

// TestHTTPRequestTimeout: a call ends after DefaultTimeout and closes its
// stream; what came of the body until then is the answer.
func TestHTTPRequestTimeout(t *testing.T) {
	for name, tc := range map[string]struct {
		sent string
		want HTTPOutput
	}{
		"no answer": {"", HTTPOutput{Status: "error",
			Message: "timed out after 1m0s; the request may have reached the application, check before sending it again"}},
		"part of a body": {"HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\npart", HTTPOutput{Status: "ok", HTTPStatus: 200, Body: "part", Truncated: true,
			Headers: map[string]string{"Content-Length": "9"}}},
		"part without a length": {"HTTP/1.1 200 OK\r\n\r\npart", HTTPOutput{Status: "ok", HTTPStatus: 200, Body: "part", Truncated: true}},
	} {
		t.Run(name, func(t *testing.T) {
			a := siteAPI(t)
			synctest.Test(t, func(t *testing.T) {
				closed := make(chan struct{})
				cs, _ := siteServer(t, a, answering(t, func(c net.Conn) {
					_, _ = io.WriteString(c, tc.sent)
					_, _ = io.Copy(io.Discard, c) // until the call closes the stream
					close(closed)
				}))
				start := time.Now()
				assert.Equal(t, tc.want, httpRequest(t, cs, nil))
				assert.Equal(t, DefaultTimeout, time.Since(start))
				<-closed
			})
		})
	}
	t.Run("long body", func(t *testing.T) { // the call does not wait for what it drops
		a := siteAPI(t)
		synctest.Test(t, func(t *testing.T) {
			cs, _ := siteServer(t, a, answering(t, func(c net.Conn) {
				_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 999999\r\n\r\n"+strings.Repeat("a", MaxOutput+1))
				_, _ = io.Copy(io.Discard, c)
			}))
			start := time.Now()
			out := httpRequest(t, cs, nil)
			assert.Equal(t, []any{"ok", MaxOutput, true}, []any{out.Status, len(out.Body), out.Truncated})
			assert.Zero(t, time.Since(start))
		})
	})
	t.Run("dial", func(t *testing.T) {
		a := siteAPI(t)
		synctest.Test(t, func(t *testing.T) {
			cs, _ := siteServer(t, a, func(ctx context.Context) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() })
			assert.Equal(t, HTTPOutput{Status: "error", Message: "timed out after 1m0s"}, httpRequest(t, cs, nil))
		})
	})
}
