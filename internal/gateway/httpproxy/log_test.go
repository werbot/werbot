package httpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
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

// loggedProxy is a proxy to u whose session records its querylog lines.
func loggedProxy(t *testing.T, u *upstream, cfg Config) (*Proxy, *connectortest.MemRecording) {
	t.Helper()
	rec := &connectortest.MemRecording{}
	s, _ := session(u.srv)
	s.Recording, s.Resource = rec, gateway.Resource{Type: "site"}
	if cfg.Upstream == nil {
		cfg.Upstream = mustURL(t, "http://app.example.test:80")
	}
	p, err := New(s, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	return p, rec
}

// lines closes the proxy's Guard, which writes every queued line, and returns them.
func lines(t *testing.T, p *Proxy, rec *connectortest.MemRecording) []dbproxy.Entry {
	t.Helper()
	require.NoError(t, p.Close())
	return rec.Entries()
}

func post(path, contentType, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, frontURL+path, strings.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	r.RemoteAddr = "198.51.100.7:40000"
	return r
}

func TestQuerylogEntry(t *testing.T) {
	const marker = "marker-marker-6f1c2a9d"
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("0123456789")) })
	sec := gateway.Secret{Kind: "basic", Value: []byte(`{"username":"user","password":"` + marker + `"}`)}
	p, rec := loggedProxy(t, u, Config{Injection: InjectionFor(sec)})

	r := get("/api/health?a=1&b=2&c=")
	r.Header.Set("Authorization", "Bearer client-token-1")
	r.Header.Set("Cookie", "sid=client-cookie-1")
	r.Header.Set("X-Api-Key", "client-key-1")
	require.Equal(t, http.StatusOK, do(p, r).Code)

	es := lines(t, p, rec)
	require.Len(t, es, 1)
	e := es[0]
	assert.Equal(t, "request", e.Kind)
	assert.Equal(t, "GET /api/health", e.Text)
	assert.Equal(t, "allow", e.Decision)
	assert.Equal(t, "GET", e.Method)
	assert.Equal(t, "grafana.apps.example.test", e.Host)
	assert.Equal(t, "/api/health", e.Path)
	assert.Equal(t, "a=***&b=***&c=", e.Query, "values are masked, an empty value stays empty")
	assert.Equal(t, 200, e.Status)
	assert.Equal(t, int64(0), e.ReqBytes)
	assert.Equal(t, int64(10), e.RespBytes)
	assert.Positive(t, e.DurationUS)
	assert.Empty(t, e.Error)

	line, err := json.Marshal(e)
	require.NoError(t, err)
	for _, secret := range []string{marker, "client-token-1", "client-cookie-1", "client-key-1", "Authorization", "Cookie"} {
		assert.NotContains(t, string(line), secret)
	}
}

// A credential value in the path is masked in the line.
func TestQuerylogRedactsPath(t *testing.T) {
	const marker = "marker-marker-6f1c2a9d"
	u := newUpstream(t, nil)
	p, rec := loggedProxy(t, u, Config{Injection: InjectionFor(gateway.Secret{Kind: "api_key", Value: []byte(marker)})})
	require.Equal(t, http.StatusOK, do(p, get("/plain")).Code)
	require.Equal(t, http.StatusOK, do(p, get("/x/"+marker)).Code)
	es := lines(t, p, rec)
	require.Len(t, es, 2)
	assert.Equal(t, "GET /plain", es[0].Text, "positive control")
	assert.Equal(t, "GET /x/[masked]", es[1].Text)
	assert.Equal(t, "/x/[masked]", es[1].Path)
}

func TestQuerylogRefusals(t *testing.T) {
	u := newUpstream(t, nil)
	p, rec := loggedProxy(t, u, Config{})
	require.Equal(t, http.StatusOK, do(p, get("/ok")).Code, "positive control")
	assert.Equal(t, 200, lines(t, p, rec)[0].Status)

	dead, deadRec := loggedProxy(t, u, Config{})
	dead.tr.DialContext = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("dial failed") }
	require.Equal(t, http.StatusBadGateway, do(dead, get("/down")).Code)
	d := lines(t, dead, deadRec)
	require.Len(t, d, 1)
	assert.Equal(t, 502, d[0].Status)
	assert.Equal(t, errUnavailable, d[0].Error)

	rooted, rootedRec := loggedProxy(t, u, Config{Upstream: mustURL(t, "http://app.example.test:80/base")})
	require.Equal(t, http.StatusBadRequest, do(rooted, get("/base/a%2Fb")).Code)
	g := lines(t, rooted, rootedRec)
	require.Len(t, g, 1)
	assert.Equal(t, "deny", g[0].Decision)
	assert.Equal(t, 400, g[0].Status)
	assert.Equal(t, "GET /base/a%2Fb", g[0].Text, "an ambiguous path is logged as sent")
	assert.Equal(t, errAmbiguousPath, g[0].Error)
}

func TestLogBodies(t *testing.T) {
	const marker = "marker-marker-6f1c2a9d"
	sec := gateway.Secret{Kind: "api_key", Value: []byte(marker)}
	cfg := Config{LogBodies: true, Injection: InjectionFor(sec)}
	cases := []struct {
		name, ctype, body, want string
	}{
		{"json keys", "application/json", `{"password":"x","n":1,"nested":{"Api_Key":"y","ok":"fine"}}`,
			`{"n":1,"nested":{"Api_Key":"[masked]","ok":"fine"},"password":"[masked]"}`},
		{"json credential value", "application/json", `{"note":"` + marker + `"}`, `{"note":"[masked]"}`},
		{"form", "application/x-www-form-urlencoded", "token=x&a=b", "a=b&token=%5Bmasked%5D"},
		{"text", "text/plain; charset=utf-8", "hello " + marker + " world", "hello [masked] world"},
		{"binary", "application/octet-stream", "\x00\x01", ""},
		{"form that does not parse is not logged", "application/x-www-form-urlencoded", "password=x&a=%zz", ""},
		{"form past the bound is not logged", "application/x-www-form-urlencoded", "a=" + strings.Repeat("a", MaxLogBody), ""},
		{"broken json is not logged", "application/json", `{"password":"x`, ""},
		{"json past the bound is not logged", "application/json", `{"a":"` + strings.Repeat("a", MaxLogBody) + `"}`, ""},
		{"text past the bound is cut", "text/plain", strings.Repeat("a", MaxLogBody+10), strings.Repeat("a", MaxLogBody) + dbproxy.Truncated},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got atomic.Value
			u := newUpstream(t, func(_ http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				got.Store(string(b))
			})
			p, rec := loggedProxy(t, u, cfg)
			require.Equal(t, http.StatusOK, do(p, post("/in", c.ctype, c.body)).Code)
			assert.Equal(t, c.body, got.Load(), "the upstream got the whole body")
			es := lines(t, p, rec)
			require.Len(t, es, 1)
			assert.Equal(t, c.want, es[0].Body)
			assert.Equal(t, int64(len(c.body)), es[0].ReqBytes)
			assert.NotContains(t, es[0].Body, marker)
		})
	}

	t.Run("off", func(t *testing.T) {
		u := newUpstream(t, nil)
		p, rec := loggedProxy(t, u, Config{})
		require.Equal(t, http.StatusOK, do(p, post("/in", "text/plain", "hello")).Code)
		assert.Empty(t, lines(t, p, rec)[0].Body)
	})
}

func TestUpstreamTruncated(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("part"))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // the upstream drops the connection mid-body
	})
	p, rec := loggedProxy(t, u, Config{})
	do(p, get("/cut"))
	es := lines(t, p, rec)
	require.Len(t, es, 1)
	assert.Equal(t, "truncated", es[0].Error)
	assert.Equal(t, 200, es[0].Status)
	assert.Equal(t, int64(4), es[0].RespBytes)

	// Behind a real server the proxy aborts the client's connection (a panic
	// the server absorbs); the line is still written.
	front, frontRec := loggedProxy(t, u, Config{})
	srv := httptest.NewServer(front)
	t.Cleanup(srv.Close)
	res, err := http.Get(srv.URL + "/cut")
	require.NoError(t, err)
	_, err = io.ReadAll(res.Body)
	_ = res.Body.Close()
	require.Error(t, err, "the client sees the break")
	srv.Close()
	require.Equal(t, "truncated", lines(t, front, frontRec)[0].Error)

	ok := newUpstream(t, nil)
	p2, rec2 := loggedProxy(t, ok, Config{})
	do(p2, get("/whole"))
	assert.Empty(t, lines(t, p2, rec2)[0].Error, "positive control: a whole answer is not truncated")
}

func TestMaskQuery(t *testing.T) {
	for in, want := range map[string]string{
		"":              "",
		"a=1&b=2":       "a=***&b=***",
		"a=&b":          "a=&***",
		"k=v=w&x=%20y":  "k=***&x=***",
		"flag&token=zz": "***&token=***",
		"a=1&&b":        "a=***&&***",
	} {
		assert.Equal(t, want, maskQuery(in), in)
	}
}

func TestSessionWithoutRecordingLogsNothing(t *testing.T) {
	u := newUpstream(t, nil)
	p := proxyTo(t, u, Config{})
	require.Equal(t, http.StatusOK, do(p, get("/")).Code)
	assert.Nil(t, p.guard)
}

// A credential value that crosses the cut of a long body is masked whole,
// not left as a prefix.
func TestLogBodySecretAtCut(t *testing.T) {
	const marker = "marker-marker-6f1c2a9d"
	u := newUpstream(t, nil)
	p, rec := loggedProxy(t, u, Config{LogBodies: true, Injection: InjectionFor(gateway.Secret{Kind: "api_key", Value: []byte(marker)})})
	body := strings.Repeat("a", MaxLogBody-3) + marker + "tail"
	require.Equal(t, http.StatusOK, do(p, post("/in", "text/plain", body)).Code)
	got := lines(t, p, rec)[0].Body
	assert.NotContains(t, got, "marker-")
	assert.True(t, strings.HasPrefix(got, strings.Repeat("a", MaxLogBody-3)+"[ma"), "the body is cut after the mask")
}

// The wrappers of the log keep the answer streaming: a flushed chunk
// reaches the client before the upstream ends.
func TestLoggedAnswerStreams(t *testing.T) {
	release := make(chan struct{})
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("first"))
		w.(http.Flusher).Flush()
		<-release
	})
	p, _ := loggedProxy(t, u, Config{})
	front := httptest.NewServer(p)
	t.Cleanup(front.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, front.URL, nil)
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = res.Body.Close() })
	buf := make([]byte, 5)
	read := make(chan error, 1)
	go func() { _, err := io.ReadFull(res.Body, buf); read <- err }()
	select {
	case err := <-read:
		require.NoError(t, err)
		assert.Equal(t, "first", string(buf))
	case <-time.After(5 * time.Second):
		t.Error("the flushed chunk did not reach the client")
	}
	close(release)
}

// The log never changes what the proxy does: a session with a recording, a
// root upstream and no Guard passes a path as sent and the line says allow.
func TestLogOnlyGuardKeepsPath(t *testing.T) {
	u := newUpstream(t, nil)
	p, rec := loggedProxy(t, u, Config{})
	require.Equal(t, http.StatusOK, do(p, get("/a/../b")).Code)
	assert.Equal(t, "/a/../b", u.last(t).RequestURI)
	es := lines(t, p, rec)
	require.Len(t, es, 1)
	assert.Equal(t, [2]any{"allow", 200}, [2]any{es[0].Decision, es[0].Status})
	assert.Equal(t, "GET /a/../b", es[0].Text)
}

// A credential value that crosses the cut of the line's text (4096 bytes) or
// of its path (64 KiB) is masked whole.
func TestQuerylogMasksBeforeCut(t *testing.T) {
	const marker = "pw-marker-6f1c2a9d"
	for name, n := range map[string]int{"text cut": 4096 - len("GET /") - 3, "path cut": dbproxy.MaxLogText - 1 - 3} {
		t.Run(name, func(t *testing.T) {
			u := newUpstream(t, nil)
			p, rec := loggedProxy(t, u, Config{Injection: InjectionFor(gateway.Secret{Kind: "api_key", Value: []byte(marker)})})
			require.Equal(t, http.StatusOK, do(p, get("/"+strings.Repeat("a", n)+marker+"tail")).Code)
			e := lines(t, p, rec)[0]
			for _, got := range []string{e.Text, e.Path} {
				assert.NotContains(t, got, "pw-")
			}
		})
	}
}
