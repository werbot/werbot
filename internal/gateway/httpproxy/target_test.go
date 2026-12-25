package httpproxy

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/werbot/werbot/internal/gateway"
)

// A request target that is not a path is refused in every session before the
// policy and the upstream; the absolute form of a path is that path, checked
// and sent.
func TestRequestTargetWithoutPath(t *testing.T) {
	const host = " HTTP/1.1\r\nHost: grafana.example.test\r\n\r\n"
	for name, c := range map[string]struct {
		rule     rule
		upstream *url.URL
		prefix   string // of the path the upstream gets
	}{
		"free":              {nil, plainUpstream(), ""},
		"checked":           {allowAll, plainUpstream(), ""},
		"free, own path":    {nil, mustURL(t, "http://app.example.test:80/base"), "/base"},
		"checked, own path": {allowAll, mustURL(t, "http://app.example.test:80/base"), "/base"},
	} {
		t.Run(name, func(t *testing.T) {
			u := newUpstream(t, nil)
			pdp := &policy{rule: c.rule}
			p, rec := l3Proxy(t, u, "grafana", pdp, gateway.SessionHooks{}, Config{Upstream: c.upstream})
			front := httptest.NewServer(p)
			t.Cleanup(front.Close)

			status, _ := send(t, front, "GET /api/x?a=1"+host)
			require.Equal(t, http.StatusOK, status, "positive control")
			for target, want := range map[string]string{
				"http://other.example.test/api/admin/x?a=1": "/api/admin/x?a=1", "http://other.example.test": "/", "http:/api/x": "/api/x",
			} {
				status, _ := send(t, front, "GET "+target+host)
				require.Equal(t, http.StatusOK, status, target)
				assert.Equal(t, c.prefix+want, u.last(t).RequestURI, target)
				if got := pdp.decided(); c.rule != nil {
					assert.Equal(t, mustURL(t, want).Path, got[len(got)-1].Query["path"], target)
				}
			}
			calls, decided := u.calls(), len(pdp.decided())
			options := httptest.NewRequest(http.MethodOptions, "*", nil) // an http.Server answers it itself, without the proxy
			assert.Equal(t, http.StatusBadRequest, do(p, options).Code)
			for _, line := range []string{"GET http:api/admin/x", "GET http:api/admin/x?a=1", "GET http:?a=1", "GET *", "CONNECT other.example.test:443"} {
				status, body := send(t, front, line+host)
				assert.Equal(t, http.StatusBadRequest, status, line)
				assert.Equal(t, errAmbiguousPath+"\n", body, line) // the upstream's own 400 has another text
			}
			assert.Equal(t, calls, u.calls(), "the upstream was called")
			assert.Len(t, pdp.decided(), decided, "the policy was asked")

			front.Close()
			served := 0
			for _, e := range lines(t, p, rec) { // a line may be written after the next request's
				if e.Error == "" {
					served++
					continue
				}
				assert.Equal(t, [2]string{"deny", errAmbiguousPath}, [2]string{e.Decision, e.Error}, e.Text)
				assert.Equal(t, []string{"opaque"}, e.Classes, e.Text)
			}
			assert.Equal(t, calls, served, "only the served requests have a line without an error")
		})
	}
}

// The outbound request never has an opaque URL, which the transport would
// send in place of the path.
func TestRewriteDropsOpaque(t *testing.T) {
	p := proxyTo(t, newUpstream(t, nil), Config{})
	in := get("/a")
	in = in.WithContext(context.WithValue(in.Context(), inboundKey{}, &inbound{}))
	out := in.Clone(in.Context())
	out.URL.Opaque = "b"
	p.rewrite(&httputil.ProxyRequest{In: in, Out: out})
	assert.Equal(t, "/a", out.URL.RequestURI())
}

// Over HTTP/2 the server resets a request whose :path is neither a path nor
// "*" before the proxy sees it; "*" is refused by the proxy.
func TestHTTP2TargetWithoutPath(t *testing.T) {
	u := newUpstream(t, nil)
	p, rec := l3Proxy(t, u, "", &policy{}, gateway.SessionHooks{}, Config{})
	front := httptest.NewUnstartedServer(p)
	front.Config.Protocols = new(http.Protocols)
	front.Config.Protocols.SetUnencryptedHTTP2(true)
	front.Start()
	t.Cleanup(front.Close)

	assert.Equal(t, "200", h2Get(t, front, "/x"), "positive control")
	assert.Equal(t, "400", h2Get(t, front, "*"))
	for _, path := range []string{"http:api/x", "http://other.example.test/api/x", "api/x", ""} {
		assert.Equal(t, http2.ErrCodeProtocol.String(), h2Get(t, front, path), path)
	}
	assert.Equal(t, 1, u.calls())
	assert.Len(t, lines(t, p, rec), 2, "the reset requests never reached the proxy")
}

// h2Get sends one GET with the raw :path and returns the status of the
// answer or the code the stream was reset with.
func h2Get(t *testing.T, srv *httptest.Server, path string) string {
	t.Helper()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // test connection
	require.NoError(t, c.SetDeadline(time.Now().Add(10*time.Second)))
	_, err = io.WriteString(c, http2.ClientPreface)
	require.NoError(t, err)
	f := http2.NewFramer(c, c)
	f.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	require.NoError(t, f.WriteSettings())
	require.NoError(t, f.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, EndStream: true, EndHeaders: true, BlockFragment: h2Headers(path)}))
	for {
		fr, err := f.ReadFrame()
		require.NoError(t, err)
		switch fr := fr.(type) {
		case *http2.MetaHeadersFrame:
			return fr.PseudoValue("status")
		case *http2.RSTStreamFrame:
			return fr.ErrCode.String()
		}
	}
}

func h2Headers(path string) []byte {
	var b bytes.Buffer
	enc := hpack.NewEncoder(&b)
	for _, f := range [][2]string{{":method", "GET"}, {":scheme", "http"}, {":authority", "grafana.example.test"}, {":path", path}} {
		_ = enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]}) // a buffer takes every write
	}
	return b.Bytes()
}
