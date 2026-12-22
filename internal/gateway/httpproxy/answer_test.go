package httpproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/mask"
)

const (
	// fieldSecret is the value of a field the preset masks, sessionSecret the
	// session's credential.
	fieldSecret   = "marker-field-41c7"
	sessionSecret = "marker/session<8d2e>"
)

// hideSession is the output masking of a session with sessionSecret.
func hideSession(b []byte) []byte { return mask.Bytes(b, [][]byte{[]byte(sessionSecret)}, true) }

// agentHooks are the hooks of an agent's session that may get 1 KiB.
func agentHooks(m func([]byte) []byte) gateway.SessionHooks {
	return gateway.SessionHooks{Limits: &gateway.AgentLimits{MaxQueries: 1000, MaxResultBytes: 1024}, Mask: m}
}

// maskingProxy is a proxy to u for a session with hooks h and the preset hetzner.
func maskingProxy(t *testing.T, u *upstream, h gateway.SessionHooks) (*Proxy, *connectortest.MemRecording) {
	t.Helper()
	return l3Proxy(t, u, "hetzner", &policy{rule: allowAll}, h, Config{MaskJSON: hetznerPaths(t), AllowWebSocket: true})
}

// answering is an upstream that answers every request with status, the
// headers h ("" for an answer without a content type) and body.
func answering(t *testing.T, status int, h map[string]string, body string) *upstream {
	t.Helper()
	return newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range h {
			w.Header().Set(k, v)
			if v == "" {
				w.Header()[k] = nil // the server does not guess it either
			}
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
}

// leaks fails when s holds a secret; it does not print it.
func leaks(t *testing.T, s string) {
	t.Helper()
	assert.False(t, strings.Contains(s, "marker"), "a secret is left")
}

func TestAgentResponseMasked(t *testing.T) {
	const body = `{"server":{"id":1,"name":"web"},"root_password":"` + fieldSecret + `","action":{"wss_url":"wss://x.example.test/` + fieldSecret + `"}}`
	const want = `{"server":{"id":1,"name":"web"},"root_password":"[masked]","action":{"wss_url":"[masked]"}}`
	for _, status := range []int{http.StatusOK, http.StatusCreated, http.StatusFound, http.StatusUnprocessableEntity, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			u := answering(t, status, map[string]string{"Content-Type": "application/json"}, body)
			ask := func(h gateway.SessionHooks) *httptest.ResponseRecorder {
				p, _ := maskingProxy(t, u, h)
				r := get("/v1/servers")
				r.Header.Set("Accept-Encoding", "gzip, br")
				r.Header.Set("Range", "bytes=0-99")
				r.Header.Set("If-Range", `"tag"`)
				return do(p, r)
			}
			w := ask(gateway.SessionHooks{Mask: hideSession}) // positive control: a person
			assert.Equal(t, body, w.Body.String())
			assert.Equal(t, status, w.Code)
			got := u.last(t).Header
			assert.Equal(t, []string{"gzip, br"}, got["Accept-Encoding"])
			assert.Equal(t, "bytes=0-99", got.Get("Range"))

			w = ask(agentHooks(nil))
			assert.Equal(t, want, w.Body.String())
			assert.Equal(t, status, w.Code)
			assert.Equal(t, strconv.Itoa(len(want)), w.Header().Get("Content-Length"))
			got = u.last(t).Header
			assert.Equal(t, []string{"identity"}, got["Accept-Encoding"])
			assert.Empty(t, got.Get("Range"))
			assert.Empty(t, got.Get("If-Range"))
		})
	}
}

// No rule of its policy and no organization setting that turns output masking
// off switches the masking of the preset's fields off.
func TestAgentMaskedWithoutPolicy(t *testing.T) {
	u := answering(t, http.StatusOK, map[string]string{"Content-Type": "application/json"}, `{"root_password":"`+fieldSecret+`"}`)
	for name, pdp := range map[string]gateway.PDP{"no rule": &policy{}, "no policy": nil} {
		t.Run(name, func(t *testing.T) {
			p, _ := l3Proxy(t, u, "hetzner", pdp, agentHooks(nil), Config{MaskJSON: hetznerPaths(t)})
			assert.Equal(t, `{"root_password":"[masked]"}`, do(p, get("/v1/servers")).Body.String())
		})
	}
}

// Every form of an answer is masked by what it is, not only by what it is
// called.
func TestAgentAnswerFormats(t *testing.T) {
	const doc, want = `{"password":"` + fieldSecret + `","n":1}`, `{"password":"[masked]","n":1}`
	const png = "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"
	cases := []struct{ name, ctype, body, want string }{
		{"json", "application/json; charset=utf-8", doc, want},
		{"json of a vendor", "application/problem+json", doc, want},
		{"json with a bad parameter", "application/json; charset", doc, want},
		{"json by an old name", "text/json", doc, want},
		{"broken json", "application/json", doc[:20], Masked},
		{"broken json of a vendor", "application/problem+json", doc + ",", Masked},
		{"ndjson", "application/x-ndjson", doc + "\n" + doc + "\n", want + "\n" + want + "\n"},
		{"broken ndjson", "application/x-ndjson", doc + "\n{\n" + doc + "\n", Masked}, // Ruling T7a-r3
		{"no type, json", "", doc, want},
		{"no type, text", "", "plain " + sessionSecret, "plain [masked]"},
		{"text that is json", "text/plain; charset=utf-8", " " + doc, " " + want},
		{"text that is several json", "text/plain", doc + "\n" + doc, want + "\n" + want},
		{"text that is json cut off", "text/plain", doc + doc[:20], Masked},
		{"text that is json cut off without a secret field", "text/plain", `{"auth":"marker\/session\u003c8d2e\u003e","n":`, Masked},
		{"text that breaks after a secret field", "text/plain", doc + " end", Masked},
		{"text that breaks at a secret field", "", `{"password": ` + fieldSecret + "}", Masked},
		{"text that breaks before any", "text/plain", `{"n":1} end`, `{"n":1} end`},
		{"text that starts as json", "text/plain", "[info] up " + sessionSecret, "[info] up [masked]"},
		{"html", "text/html", "<p>" + sessionSecret + "</p>", "<p>[masked]</p>"},
		{"yaml", "application/yaml", "a: 1\nb: " + sessionSecret + "\n", "a: 1\nb: [masked]\n"},
		{"json of an unknown type", "application/octet-stream", doc, want},
		{"event stream", "text/event-stream", "data: " + sessionSecret + "\n\n", "data: [masked]\n\n"},
		{"empty", "application/json", "", ""},
		{"image", "image/png", png, png},
		{"archive past the limit", "application/gzip", "\x1f\x8b\x08" + strings.Repeat("\x00", 4096), "\x1f\x8b\x08" + strings.Repeat("\x00", 4096)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			u := answering(t, http.StatusOK, map[string]string{"Content-Type": c.ctype}, c.body)
			p, _ := maskingProxy(t, u, gateway.SessionHooks{}) // positive control: a person
			assert.True(t, do(p, get("/x")).Body.String() == c.body, "a person gets the original")

			p, _ = maskingProxy(t, u, agentHooks(hideSession))
			w := do(p, get("/x"))
			require.Equal(t, http.StatusOK, w.Code)
			assert.True(t, w.Body.String() == c.want, "the agent gets the masked answer")
			leaks(t, w.Body.String())
		})
	}
}

// An answer without a body keeps its status and headers, whatever they say of
// the body it stands for.
func TestAgentAnswerWithoutBody(t *testing.T) {
	for _, c := range []struct {
		method string
		status int
	}{{http.MethodHead, http.StatusOK}, {http.MethodGet, http.StatusNotModified}, {http.MethodDelete, http.StatusNoContent}} {
		t.Run(c.method+" "+strconv.Itoa(c.status), func(t *testing.T) {
			u := answering(t, c.status, map[string]string{"Content-Type": "application/json", "Content-Encoding": "gzip", "Etag": `"1"`}, "")
			p, _ := maskingProxy(t, u, agentHooks(hideSession))
			w := do(p, request(c.method, "/x"))
			assert.Equal(t, c.status, w.Code)
			assert.Equal(t, `"1"`, w.Header().Get("Etag"))
			assert.Empty(t, w.Body.String())
		})
	}
}

// An answer that breaks off is refused as a whole; one with more bytes than
// it declared ends where it said.
func TestAgentAnswerOfAnotherLength(t *testing.T) {
	const doc = `{"password":"` + fieldSecret + `"}`
	raw := func(length int) *upstream {
		return newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
			c, bw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			_, _ = bw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: " + strconv.Itoa(length) + "\r\n\r\n" + doc)
			_ = bw.Flush()
			_ = c.Close()
		})
	}
	whole, _ := maskingProxy(t, raw(len(doc)), agentHooks(nil)) // positive control
	assert.Equal(t, `{"password":"[masked]"}`, do(whole, get("/x")).Body.String())

	short, rec := maskingProxy(t, raw(len(doc)+1), agentHooks(nil))
	w := do(short, get("/x"))
	assert.Equal(t, http.StatusBadGateway, w.Code)
	assert.Equal(t, errUnavailable+"\n", w.Body.String())
	assert.Equal(t, errUnavailable, lines(t, short, rec)[0].Error)

	long, _ := maskingProxy(t, raw(len(doc)-1), agentHooks(nil))
	assert.Equal(t, Masked, do(long, get("/x")).Body.String())
}

func TestAgentAnswerDropsTrailers(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Trailer", "X-Sum")
		_, _ = io.WriteString(w, `{"a":1}`)
		w.Header().Set("X-Sum", fieldSecret)
	})
	person, _ := maskingProxy(t, u, gateway.SessionHooks{})
	assert.Len(t, do(person, get("/x")).Result().Trailer, 1, "positive control")
	p, _ := maskingProxy(t, u, agentHooks(nil))
	w := do(p, get("/x"))
	assert.Equal(t, `{"a":1}`, w.Body.String())
	assert.Empty(t, w.Result().Trailer)
	assert.Empty(t, w.Header().Get("Trailer"))
}

// The session's credential an application answers with is masked for an agent.
func TestSessionMaskForAgent(t *testing.T) {
	cases := []struct{ name, ctype, body, want string }{
		{"text", "text/plain", "Authorization: Bearer " + sessionSecret + "\n", "Authorization: Bearer [masked]\n"},
		{"json", "application/json", `{"password":"x","auth":"Bearer ` + sessionSecret + `","n":1}`, `{"password":"[masked]","auth":"Bearer [masked]","n":1}`},
		{"json with escapes", "application/json", `{"auth":"marker\/session\u003c8d2e\u003e"}`, `{"auth":"[masked]"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			u := answering(t, http.StatusOK, map[string]string{"Content-Type": c.ctype}, c.body)
			person, _ := maskingProxy(t, u, gateway.SessionHooks{Mask: hideSession})
			assert.True(t, do(person, get("/x")).Body.String() == c.body, "positive control: a person gets the original")
			p, _ := maskingProxy(t, u, agentHooks(hideSession))
			w := do(p, get("/x"))
			assert.Equal(t, c.want, w.Body.String())
		})
	}
	t.Run("without preset fields", func(t *testing.T) {
		u := answering(t, http.StatusOK, map[string]string{"Content-Type": "application/json"}, `{"password":"x","auth":"`+sessionSecret+`"}`)
		p, _ := l3Proxy(t, u, "grafana", &policy{rule: allowAll}, agentHooks(hideSession), Config{})
		assert.Equal(t, `{"password":"x","auth":"[masked]"}`, do(p, get("/x")).Body.String())
	})
}
