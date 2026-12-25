package httpproxy

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// A text that a client may read as JSON is filtered as JSON when it is one
// value, and refused when it is not and could hide a value in an escape
// (Ruling T7b-d); any other text is one cell.
func TestOutputFilterTextAsJSON(t *testing.T) {
	const esc = `\u0034111111111111111` // testPAN
	const refused = ""
	cases := []struct{ name, body, want string }{
		{"a string", `"` + esc + `"`, `"[pan]"`},
		{"a string with spaces about it", " \"" + esc + "\"\n", " \"[pan]\"\n"},
		{"a literal", "true", "true"},
		{"an object", `{"c":"` + esc + `"}`, `{"c":"[pan]"}`},
		{"an object after a byte order mark", "\ufeff" + `{"c":"` + esc + `"}`, `{"c":"[pan]"}`},
		{"several objects", `{"c":"` + esc + `"}` + "\n" + `["` + esc + `"]`, `{"c":"[pan]"}` + "\n" + `["[pan]"]`},
		{"a name twice", `{"c":"` + esc + `","c":"x"}`, refused},
		{"cut off", `{"c":"` + esc, refused},
		{"an array with an end that is none", `["` + esc + `"],`, refused},
		{"a string cut off", `"` + esc, refused},
		{"two strings", `"a" "` + esc + `"`, refused},
		{"behind a prefix", ")]}'\n" + `{"c":"` + esc + `"}`, refused},
		{"nested too deep", strings.Repeat("[", 10001) + `"` + esc + `"` + strings.Repeat("]", 10001), refused},
		{"a name twice without an escape", `{"c":"` + testPAN + `","c":"x"}`, `{"c":"[pan]","c":"x"}`},
		{"behind a prefix without an escape", ")]}'\n" + `{"c":"` + testPAN + `"}`, ")]}'\n" + `{"c":"[pan]"}`},
		{"a log line", "[info] " + testPAN, "[info] [pan]"},
		{"several numbers", "1111 " + testPAN, "1111 [pan]"},
		{"a text with an escape", `path C:\users ` + testPAN, `path C:\users [pan]`},
	}
	for _, c := range cases {
		for _, ctype := range []string{"", "text/plain", "application/octet-stream"} {
			t.Run(c.name+" as "+ctype, func(t *testing.T) {
				u := answering(t, http.StatusOK, map[string]string{"Content-Type": ctype}, c.body)
				require.Equal(t, c.body, do(filterProxy(t, u, gateway.SessionHooks{}), get("/x")).Body.String(), "positive control: no filter")
				f := gateway.NewFilter(&panFilter{})
				h := gateway.SessionHooks{Filter: f}
				w := do(filterProxy(t, u, h), get("/x"))
				if c.want == refused {
					assert.Contains(t, refusedAnswerOf(t, w), "cannot be masked")
				} else {
					assert.Equal(t, http.StatusOK, w.Code)
					assert.Equal(t, c.want, w.Body.String())
				}
				assert.True(t, alive(f), "the session goes on")
			})
		}
	}
}

// A script or a style is no JSON that a client reads: an escape in it does not
// refuse it (Ruling T7b-d2). It is filtered as text, or as JSON when it is that.
func TestOutputFilterScript(t *testing.T) {
	const esc = `\u0034111111111111111` // testPAN
	script := `"use strict";let e="\u00e9",c="` + testPAN + `"`
	h := gateway.SessionHooks{Filter: gateway.NewFilter(&panFilter{})}
	ask := func(ctype, body string) (int, string) {
		w := do(filterProxy(t, answering(t, http.StatusOK, map[string]string{"Content-Type": ctype}, body), h), get("/x"))
		return w.Code, w.Body.String()
	}
	for _, ctype := range []string{"text/javascript; charset=utf-8", "application/javascript", "application/x-javascript", "Text/JavaScript", "application/ecmascript", "text/css"} {
		status, body := ask(ctype, script)
		assert.Equal(t, http.StatusOK, status, ctype)
		assert.Equal(t, strings.ReplaceAll(script, testPAN, "[pan]"), body, ctype)
		_, body = ask(ctype, `{"c":"`+esc+`"}`)
		assert.Equal(t, `{"c":"[pan]"}`, body, ctype)
	}
	for _, ctype := range []string{"", "text/plain", "text/html", "application/octet-stream"} {
		status, _ := ask(ctype, script)
		assert.Equal(t, http.StatusBadGateway, status, "still refused as "+ctype)
	}
}

// The exemption of scripts and styles is only for what can be one: an answer
// that every Content-Type line declares as code and that does not begin with the
// prefix of guarded JSON.
func TestOutputFilterNoScript(t *testing.T) {
	const cut, prefixed = `"\u0034111111111111111`, ")]}'\n" + `{"c":"\u0034111111111111111"}` // testPAN
	js, css, plain, json := "text/javascript", "text/css; charset=utf-8", "text/plain", "application/json"
	for _, c := range []struct {
		name   string
		ctypes []string
		body   string
		status int
	}{
		{"one line", []string{js}, cut, http.StatusOK},
		{"both lines are code", []string{js, css}, cut, http.StatusOK},
		{"the second line is JSON", []string{js, json}, cut, http.StatusBadGateway},
		{"the second line is text", []string{css, plain}, cut, http.StatusBadGateway},
		{"the second line is empty", []string{js, ""}, cut, http.StatusBadGateway},
		{"the first line is text", []string{plain, js}, cut, http.StatusBadGateway},
		{"the prefix in a script", []string{js}, prefixed, http.StatusBadGateway},
		{"the prefix in a style", []string{css}, " " + prefixed, http.StatusBadGateway},
		{"the prefix without an escape", []string{js}, ")]}'\n" + testPAN, http.StatusOK},
	} {
		u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["Content-Type"] = c.ctypes
			_, _ = io.WriteString(w, c.body)
		})
		require.Equal(t, c.body, do(filterProxy(t, u, gateway.SessionHooks{}), get("/x")).Body.String(), "positive control: no filter, "+c.name)
		for name, h := range filterSessions(gateway.NewFilter(&panFilter{})) {
			assert.Equal(t, c.status, do(filterProxy(t, u, h), get("/x")).Code, c.name+", "+name)
		}
	}
}

// A declared charset in which the filter would read other characters than the
// client is refused (Ruling T7b-e).
func TestOutputFilterCharset(t *testing.T) {
	read := []string{"text/plain", "text/plain; charset=utf-8", `text/html; charset="UTF-8"`, "text/html; charset=utf8", "text/plain; charset=US-ASCII",
		"text/plain; charset=ISO-8859-15", "text/plain; charset=windows-1252", "application/json; charset=utf-8", "text/plain; format=flowed"}
	refused := []string{"text/plain; charset=iso-2022-jp", "text/html; charset=UTF-7", "text/plain; charset=utf-16le", "application/json; charset=utf-32",
		"text/plain; charset=hz-gb-2312", "text/plain; charset=x-user-defined", "text/plain; charset=utf-8; charset=iso-2022-jp", "text/plain; charset"}
	ask := func(ctypes []string, h gateway.SessionHooks) (int, string) {
		u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["Content-Type"] = ctypes
			_, _ = io.WriteString(w, `"`+testPAN+`"`)
		})
		w := do(filterProxy(t, u, h), get("/x"))
		return w.Code, w.Body.String()
	}
	for name, h := range filterSessions(gateway.NewFilter(&panFilter{})) {
		for _, ctype := range read {
			status, body := ask([]string{ctype}, h)
			assert.Equal(t, http.StatusOK, status, name+" "+ctype)
			assert.Equal(t, `"[pan]"`, body, name+" "+ctype)
		}
		for _, ctype := range refused {
			status, _ := ask([]string{ctype}, gateway.SessionHooks{})
			require.Equal(t, http.StatusOK, status, "positive control: no filter, "+ctype)
			status, body := ask([]string{ctype}, h)
			assert.Equal(t, http.StatusBadGateway, status, name+" "+ctype)
			assert.NotContains(t, body, testPAN, name+" "+ctype)
		}
		status, _ := ask([]string{"text/plain", "text/plain; charset=iso-2022-jp"}, h)
		assert.Equal(t, http.StatusBadGateway, status, name+" in a second header line")
	}
}

// An answer that breaks off is refused whole and nothing of it passes; the
// filter did not fail.
func TestOutputFilterCutOff(t *testing.T) {
	for _, head := range []string{"Content-Length: 100\r\n\r\n" + testPAN, "Transfer-Encoding: chunked\r\n\r\n10\r\n" + testPAN + "\r\n"} {
		u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
			c, bw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			_, _ = bw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n" + head)
			_ = bw.Flush()
			_ = c.Close()
		})
		assert.Contains(t, do(filterProxy(t, u, gateway.SessionHooks{}), get("/x")).Body.String(), testPAN, "positive control: no filter")
		f := gateway.NewFilter(&panFilter{})
		for name, h := range filterSessions(f) {
			w := do(filterProxy(t, u, h), get("/x"))
			assert.Equal(t, http.StatusBadGateway, w.Code, name)
			assert.Equal(t, errUnavailable+"\n", w.Body.String(), name)
		}
		assert.True(t, alive(f), "the session goes on")
	}
}

// closeNote is a body that notes its Close.
type closeNote struct {
	io.Reader
	closed bool
}

func (c *closeNote) Close() error { c.closed = true; return nil }

// What an application sends after an answer that has no body is dropped under
// the masking and the filter: over HTTP/2 the transport hands it on.
func TestBodyOfBodylessDropped(t *testing.T) {
	sessions := filterSessions(gateway.NewFilter(&panFilter{}))
	sessions["masked agent without a filter"] = agentHooks(hideSession)
	for _, c := range []struct {
		method string
		status int
	}{{http.MethodGet, 204}, {http.MethodGet, 304}, {http.MethodHead, 200}} {
		answer := func() (*http.Response, *closeNote) {
			b := &closeNote{Reader: strings.NewReader(testPAN)}
			return &http.Response{StatusCode: c.status, Header: http.Header{"Content-Encoding": {"gzip"}}, Body: b,
				Trailer: http.Header{"X-Sum": {testPAN}}, Request: request(c.method, "/x")}, b
		}
		for name, h := range sessions {
			resp, b := answer()
			require.NoError(t, newAnswerMask(nil, h).of(&inbound{}).apply(resp), name)
			assert.Equal(t, http.NoBody, resp.Body, name)
			assert.Empty(t, resp.Trailer, name)
			assert.True(t, b.closed, name)
		}
		resp, b := answer()
		require.NoError(t, newAnswerMask(nil, gateway.SessionHooks{}).of(&inbound{}).apply(resp))
		assert.Same(t, b, resp.Body, "a person without a filter gets the answer as it came")
	}
}
