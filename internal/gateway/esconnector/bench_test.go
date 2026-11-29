package esconnector

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/werbot/werbot/internal/gateway"
)

// The hot-path payloads, against the fake database on loopback (Ruling G19).
const (
	repeatPath = "/idx/_search"
	streamPath = "/stream/_search"
	streamSize = 64 << 20 // a stream reply is 64 MiB
)

// newBody is the i-th distinct search body of about 300 bytes: every one
// misses the class cache.
func newBody(i int) string {
	return `{"query":{"bool":{"must":[{"match":{"title":"werbot ` + strconv.Itoa(i) + `"}},{"range":{"ts":{"gte":"now-1d"}}}],` +
		`"filter":[{"term":{"status":"published"}},{"terms":{"tags":["db","proxy","audit"]}}]}},"size":20,` +
		`"sort":[{"ts":"desc"}],"_source":["title","ts","status"],"aggs":{"by_tag":{"terms":{"field":"tags"}}}}`
}

// allowPDP allows every operation of a profile with query rules, so every
// operation is checked; it keeps nothing, as samples would grow it.
type allowPDP struct{}

func (allowPDP) Decide(gateway.AccessRequest) gateway.Decision {
	return gateway.Decision{Allow: true, Reasons: []string{"binding:b"}}
}

func (allowPDP) Version() string { return "v1" }

func (allowPDP) QueryProfile(gateway.AccessRequest) gateway.QueryProfile {
	return gateway.QueryProfile{Rules: true}
}

// ruled are the hooks of a person with query rules, or of an agent with the
// stage-18 limits (max_queries out of the samples' reach; the stream
// scenario runs without hooks).
func ruled(agent bool) gateway.SessionHooks {
	h := gateway.SessionHooks{PDP: allowPDP{}}
	if agent {
		h.Limits = &gateway.AgentLimits{MaxResultBytes: 1 << 20, MaxQueries: 1 << 30}
	}
	return h
}

// streamReply is the body of a stream reply.
var streamReply = bytes.Repeat([]byte("x"), streamSize)

// benchES is a fake database that records nothing: a small JSON reply, or
// streamSize bytes on streamPath.
func benchES(tb testing.TB) *fakeES {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == streamPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(streamReply)
			return
		}
		esJSON(w, http.StatusOK, `{"took":1,"hits":{"total":{"value":0},"hits":[]}}`)
	}))
	tb.Cleanup(srv.Close)
	return &fakeES{Server: srv}
}

// benchGW is the gateway in front of es with hooks; agent_username "app".
func benchGW(tb testing.TB, es *fakeES, hooks gateway.SessionHooks) string {
	return "http://" + listenGW(tb, es.URL, agentUser, passwordSecret(marker), hooks)
}

// keepAlive is a client of one kept connection per host.
func keepAlive() *http.Client {
	return &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1, DisableCompression: true}}
}

// call sends one request to base+path with body (a search when not empty)
// and reads the reply whole.
func call(c *http.Client, base, path, body string) error {
	method, rd := http.MethodGet, io.Reader(nil)
	if body != "" {
		method, rd = http.MethodPost, strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, base+path, rd)
	if err != nil {
		return err
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return err
}

// benchCall runs one call per iteration, path and body by the iteration.
func benchCall(b *testing.B, base string, c *http.Client, path string, body func(i int) string) {
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		if err := call(c, base, path, body(i)); err != nil {
			b.Fatal(err)
		}
		i++
	}
}

func noBody(int) string { return "" }

// BenchmarkESPassthrough: a repeated search through the gateway, checked.
func BenchmarkESPassthrough(b *testing.B) {
	benchCall(b, benchGW(b, benchES(b), ruled(false)), keepAlive(), repeatPath, noBody)
}

// BenchmarkESNewRequest: distinct 300-byte search bodies through the gateway, checked.
func BenchmarkESNewRequest(b *testing.B) {
	benchCall(b, benchGW(b, benchES(b), ruled(false)), keepAlive(), "/idx/_search", newBody)
}

// BenchmarkESThroughput: a 64 MiB reply through the gateway.
func BenchmarkESThroughput(b *testing.B) {
	b.SetBytes(streamSize)
	benchCall(b, benchGW(b, benchES(b), gateway.SessionHooks{}), keepAlive(), streamPath, noBody)
}

// BenchmarkESConnect: a new connection and its first request through the gateway.
func BenchmarkESConnect(b *testing.B) {
	base := benchGW(b, benchES(b), gateway.SessionHooks{})
	benchCall(b, base, &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}, repeatPath, noBody)
}

// timed is the duration of f; a failure fails the test.
func timed(tb testing.TB, f func() error) time.Duration {
	t0 := time.Now()
	if err := f(); err != nil {
		tb.Fatal(err)
	}
	return time.Since(t0)
}
