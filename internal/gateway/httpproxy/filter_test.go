package httpproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// testPAN is a published card-network test number.
const testPAN = "4111111111111111"

// panFilter masks testPAN in cells and in the values of JSON documents, which it
// decodes, as "[pan]". It notes whether it ever got a secret; it fails on "boom"
// and counts its calls for answers (a querylog line passes it at any time).
type panFilter struct {
	secret     atomic.Bool
	json, cell atomic.Int64
}

func (*panFilter) Stream(io.Writer) io.WriteCloser { panic("not a stream") }

func (f *panFilter) mask(v []byte) []byte {
	if bytes.Contains(v, []byte("marker")) {
		f.secret.Store(true)
	}
	return bytes.ReplaceAll(v, []byte(testPAN), []byte("[pan]"))
}

func (f *panFilter) Cell(_ string, v []byte) []byte {
	f.cell.Add(1)
	if bytes.Contains(v, []byte("boom")) {
		panic("filter panicked on " + testPAN)
	}
	return f.mask(v)
}

func (f *panFilter) JSON(v []byte) ([]byte, error) {
	if !bytes.Contains(v, []byte(`"decision":`)) {
		f.json.Add(1)
	}
	var doc any
	if err := json.Unmarshal(v, &doc); err != nil {
		return nil, err
	}
	if bytes.Contains(v, []byte("boom")) {
		return nil, errors.New("cannot mask " + testPAN)
	}
	b, err := json.Marshal(doc)
	return f.mask(b), err
}

// filterSessions are the hooks of the sessions a filter applies to: of a person,
// of an agent with nothing to mask and of one with output masking.
func filterSessions(f *gateway.Filter) map[string]gateway.SessionHooks {
	plain, masking := agentHooks(nil), agentHooks(hideSession)
	plain.Filter, masking.Filter = f, f
	return map[string]gateway.SessionHooks{"person": {Filter: f}, "agent": plain, "masked agent": masking}
}

// filterProxy is a proxy to u for a session with hooks h, of a preset without
// secret fields.
func filterProxy(t *testing.T, u *upstream, h gateway.SessionHooks) *Proxy {
	t.Helper()
	p, _ := l3Proxy(t, u, "grafana", &policy{rule: allowAll}, h, Config{AllowWebSocket: true})
	return p
}

// Under the output filter every answer that is text or JSON passes it whole, by
// what it is, with its length set anew; without one it is as it came.
func TestOutputFilterHTTP(t *testing.T) {
	const doc, want = `{"card":"` + testPAN + `","n":1}`, `{"card":"[pan]","n":1}`
	cases := []struct {
		name       string
		status     int
		ctype      string
		body, want string
		json, cell int64
	}{
		{"json", 200, "application/json; charset=utf-8", doc, want, 1, 0},
		{"json of an error", 500, "application/problem+json", doc, want, 1, 0},
		{"json of a redirect", 302, "application/json", doc, want, 1, 0},
		{"json with escapes", 200, "application/json", `{"card":"\u0034111111111111111"}`, `{"card":"[pan]"}`, 1, 0},
		{"json after a byte order mark", 200, "application/json", "\ufeff" + doc, want, 1, 0},
		{"ndjson", 200, "application/x-ndjson", doc + "\r\n\n" + doc + "\n", want + "\r\n\n" + want + "\n", 2, 0},
		{"html", 200, "text/html; charset=utf-8", "<p>" + testPAN + "</p>", "<p>[pan]</p>", 0, 1},
		{"text that is json with escapes", 200, "text/plain", `{"card":"\u0034111111111111111"}`, `{"card":"[pan]"}`, 1, 0},
		{"text that starts as json", 200, "text/plain", "[info] " + testPAN, "[info] [pan]", 0, 1},
		{"no type", 200, "", "card " + testPAN, "card [pan]", 0, 1},
		{"no type, json", 200, "", doc, want, 1, 0},
		{"a script", 200, "application/javascript", "let c='" + testPAN + "'", "let c='[pan]'", 0, 1},
		{"a drawing in xml", 200, "image/svg+xml", "<svg>" + testPAN + "</svg>", "<svg>[pan]</svg>", 0, 1},
		{"empty", 200, "application/json", "", "", 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			u := answering(t, c.status, map[string]string{"Content-Type": c.ctype}, c.body)
			w := do(filterProxy(t, u, gateway.SessionHooks{}), get("/x"))
			require.Equal(t, c.body, w.Body.String(), "positive control: no filter")
			sf := &panFilter{}
			for name, h := range filterSessions(gateway.NewFilter(sf)) {
				sf.json.Store(0)
				sf.cell.Store(0)
				w := do(filterProxy(t, u, h), get("/x"))
				assert.Equal(t, c.status, w.Code, name)
				assert.Equal(t, c.want, w.Body.String(), name)
				assert.Equal(t, strconv.Itoa(len(c.want)), w.Header().Get("Content-Length"), name)
				if c.name != "text that starts as json" { // it is tried as JSON first
					assert.Equal(t, c.json, sf.json.Load(), name)
				}
				assert.Equal(t, c.cell, sf.cell.Load(), name)
			}
		})
	}
}

// Under the output filter the application is asked for whole answers without a
// content encoding; without one it gets what the client asked for.
func TestOutputFilterRequest(t *testing.T) {
	u := answering(t, http.StatusOK, nil, "x")
	ask := func(h gateway.SessionHooks) http.Header {
		r := get("/x")
		r.Header.Set("Accept-Encoding", "gzip, br")
		r.Header.Set("Range", "bytes=0-99")
		r.Header.Set("If-Range", `"tag"`)
		require.Equal(t, http.StatusOK, do(filterProxy(t, u, h), r).Code)
		return u.last(t).Header
	}
	got := ask(gateway.SessionHooks{})
	assert.Equal(t, []string{"gzip, br"}, got["Accept-Encoding"], "positive control: no filter")
	assert.Equal(t, []string{"bytes=0-99"}, got["Range"])
	for name, h := range filterSessions(gateway.NewFilter(&panFilter{})) {
		got = ask(h)
		assert.Equal(t, []string{"identity"}, got["Accept-Encoding"], name)
		assert.Empty(t, got["Range"], name)
		assert.Empty(t, got["If-Range"], name)
	}
}

// The agent's masking runs first, so the filter never gets a secret, and both
// hold in the answer. A person's answer is only filtered.
func TestOutputFilterAfterMask(t *testing.T) {
	for _, c := range []struct{ name, ctype, body, person, agent string }{
		{"json", "application/json",
			`{"auth":"` + sessionSecret + `","card":"` + testPAN + `","password":"` + fieldSecret + `"}`,
			`{"auth":"marker/session\u003c8d2e\u003e","card":"[pan]","password":"` + fieldSecret + `"}`,
			`{"auth":"[masked]","card":"[pan]","password":"[masked]"}`},
		{"text", "text/plain", testPAN + " " + sessionSecret, "[pan] " + sessionSecret, "[pan] [masked]"},
		{"json that is cut off", "text/plain", `{"password":"` + fieldSecret, `{"password":"` + fieldSecret, Masked},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := answering(t, http.StatusOK, map[string]string{"Content-Type": c.ctype}, c.body)
			sf := &panFilter{}
			p, _ := maskingProxy(t, u, gateway.SessionHooks{Mask: hideSession, Filter: gateway.NewFilter(sf)})
			assert.True(t, do(p, get("/x")).Body.String() == c.person, "a person's answer is filtered only")
			assert.True(t, sf.secret.Load(), "positive control: the filter notes a secret")

			sf = &panFilter{}
			h := agentHooks(hideSession)
			h.Filter = gateway.NewFilter(sf)
			p, _ = maskingProxy(t, u, h)
			assert.True(t, do(p, get("/x")).Body.String() == c.agent, "an agent's answer is masked and filtered")
			assert.False(t, sf.secret.Load(), "the filter got a secret")
		})
	}
}

// An answer without a body keeps its status and headers. Headers pass the filter
// by, as in the other connectors; the trailers of a filtered body do not pass.
func TestOutputFilterHeaders(t *testing.T) {
	for _, c := range []struct {
		method string
		status int
	}{{http.MethodHead, 200}, {http.MethodGet, 304}, {http.MethodDelete, 204}, {http.MethodGet, 200}} {
		u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("X-Card", testPAN)
			if c.method == http.MethodHead {
				w.Header().Set("Content-Encoding", "gzip")
			}
			if c.method == http.MethodGet && c.status == 200 {
				w.Header().Set("Trailer", "X-Sum")
				defer w.Header().Set("X-Sum", testPAN)
			}
			w.WriteHeader(c.status)
			if c.status == 200 {
				_, _ = io.WriteString(w, testPAN)
			}
		})
		for name, h := range filterSessions(gateway.NewFilter(&panFilter{})) {
			w := do(filterProxy(t, u, h), request(c.method, "/x"))
			assert.Equal(t, c.status, w.Code, name)
			assert.Equal(t, testPAN, w.Header().Get("X-Card"), name)
			assert.NotContains(t, w.Body.String(), testPAN, name)
			assert.Empty(t, w.Result().Trailer, name)
		}
		if c.method == http.MethodGet && c.status == 200 {
			w := do(filterProxy(t, u, gateway.SessionHooks{}), get("/x"))
			assert.Len(t, w.Result().Trailer, 1, "positive control: no filter")
		}
	}
}

// The querylog line of a filtered session passes the filter, without the
// session's credential.
func TestSiteLogFilteredAndRedacted(t *testing.T) {
	u := answering(t, http.StatusOK, nil, "x")
	line := func(h gateway.SessionHooks) string {
		h.Redact = func(s string) string { return strings.ReplaceAll(s, "marker-in-line", "[redacted]") }
		p, rec := l3Proxy(t, u, "grafana", &policy{rule: allowAll}, h, Config{LogBodies: true,
			Injection: InjectionFor(gateway.Secret{Kind: "api_key", Value: []byte(sessionSecret)})})
		r := post("/cards/"+testPAN, "application/json", `{"card":"`+testPAN+`","auth":"`+sessionSecret+`","note":"marker-in-line"}`)
		require.Equal(t, http.StatusOK, do(p, r).Code)
		require.NoError(t, p.Close())
		require.Equal(t, 1, rec.Len())
		return eventText(t, rec.Events()[0])
	}
	got := line(gateway.SessionHooks{})
	assert.Contains(t, got, testPAN, "positive control: no filter")
	leaks(t, got)
	for name, h := range filterSessions(gateway.NewFilter(&panFilter{})) {
		got = line(h)
		assert.NotContains(t, got, testPAN, name)
		assert.Contains(t, got, "/cards/[pan]", name)
		leaks(t, got)
	}
}
