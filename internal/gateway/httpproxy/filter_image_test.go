package httpproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// serving is an upstream that answers every request with status, the headers h
// and body.
func serving(t *testing.T, status int, h http.Header, body string) *upstream {
	t.Helper()
	return newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		for k, vs := range h {
			w.Header()[k] = vs
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
}

// An image or a font passes the output filter as it came, whoever asks, when
// its type and its content both say so; the filter does not look inside it.
func TestOutputFilterImages(t *testing.T) {
	const zeros = "\x00\x00\x00\x00\x00\x00\x00\x00"
	for _, c := range []struct{ name, ctype, head string }{
		{"png", "image/png", pngHead},
		{"png in capitals with a parameter", "Image/PNG; charset=utf-8", pngHead},
		{"jpeg", "image/jpeg", "\xff\xd8\xff\xe0\x00\x10JFIF\x00"},
		{"gif", "image/gif", "GIF89a\x01\x00\x01\x00\x80\x00\x00"},
		{"webp", "image/webp", "RIFF\x24\x00\x00\x00WEBPVP8 "},
		{"bmp", "image/bmp", "BM\x46\x00\x00\x00\x00\x00\x00\x00"},
		{"icon", "image/vnd.microsoft.icon", "\x00\x00\x01\x00\x01\x00"},
		{"woff", "font/woff", "wOFF\x00\x01\x00\x00"},
		{"woff2", "font/woff2", "wOF2\x00\x01\x00\x00"},
		{"woff by an old name", "application/font-woff", "wOFF\x00\x01\x00\x00"},
		{"ttf by an old name", "application/x-font-ttf", "\x00\x01\x00\x00"},
		{"otf", "font/otf", "OTTO\x00\x0a"},
		{"ttc", "font/collection", "ttcf\x00\x01\x00\x00"},
		{"eot", "application/vnd.ms-fontobject", strings.Repeat("\x01", 34) + "LP" + zeros},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, body := range []string{c.head + zeros + testPAN, c.head + strings.Repeat(zeros, 1024) + testPAN} { // the agent's limit is 1 KiB
				u := serving(t, http.StatusOK, http.Header{"Content-Type": {c.ctype}, "Etag": {`"1"`}}, body)
				want := do(filterProxy(t, u, gateway.SessionHooks{}), get("/x")).Result()
				sf := &panFilter{}
				for name, h := range filterSessions(gateway.NewFilter(sf)) {
					w := do(filterProxy(t, u, h), get("/x"))
					require.Equal(t, http.StatusOK, w.Code, name)
					assert.True(t, w.Body.String() == body, "%s: every byte passes", name)
					got := w.Result().Header
					got["Date"] = want.Header["Date"]
					assert.Equal(t, want.Header, got, name)
				}
				assert.Zero(t, sf.json.Load()+sf.cell.Load(), "the filter does not see it")
			}
		})
	}
}

// Only one of the two, or a content that may be a text, is not enough: such an
// answer is refused, and a text under the type of an image is filtered.
func TestOutputFilterNoImage(t *testing.T) {
	const image = pngHead + testPAN
	typed := func(ctypes ...string) http.Header { return http.Header{"Content-Type": ctypes} }
	for _, c := range []struct {
		name   string
		status int
		h      http.Header
		body   string
		format string // of the refusal, "" for a filtered text
	}{
		{"a text as an image", 200, typed("image/png"), "card " + testPAN, ""},
		{"a page as a font", 200, typed("font/woff2"), "<html><p>" + testPAN + "</p></html>", ""},
		{"an image as a text", 200, typed("text/plain"), image, "text/plain"},
		{"an image as a document", 200, typed("application/pdf"), image, "application/pdf"},
		{"a font of no type", 200, typed("application/octet-stream"), "wOF2\x00\x01\x00\x00" + testPAN, "application/octet-stream"},
		{"an archive as an image", 200, typed("image/png"), "PK\x03\x04\x00" + testPAN, "image/png"},
		{"a compressed drawing", 200, typed("image/svg+xml"), "\x1f\x8b\x08\x00" + testPAN, "image/svg+xml"},
		{"an image of an unknown form", 200, typed("image/avif"), "\x00\x00\x00\x20ftypavif" + testPAN, "image/avif"},
		{"a text with the first letters of an image", 200, typed("image/bmp"), "BM card " + testPAN, "image/bmp"},
		{"a drawing with the letters of a font", 200, typed("image/svg+xml"), `<svg viewBox="0 0 9 9"><g id="the LP">` + testPAN + "</g></svg>", "image/svg+xml"},
		{"an image as a drawing in xml", 200, typed("image/svg+xml"), image, "image/svg+xml"},
		{"an image as another xml", 200, typed("image/vnd.example+xml"), image, "image/vnd.example+xml"},
		{"an image as a bitmap in text", 200, typed("image/x-xpixmap"), image, "image/x-xpixmap"},
		{"the start of a signature", 200, typed("image/png"), "\x89PN\x00", "image/png"},
		{"a second type", 200, typed("image/png", "text/html"), image, "image/png"},
		{"a second type in the line", 200, typed("image/png, text/html"), image, "unknown"},
		{"a type that cannot be read", 200, typed("image/"), image, "unknown"},
		{"an encoded image", 200, http.Header{"Content-Type": {"image/png"}, "Content-Encoding": {"br"}}, image, "br"},
		{"a part of an image", 206, typed("image/png"), image, "partial content"},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := serving(t, c.status, c.h, c.body)
			require.True(t, do(filterProxy(t, u, gateway.SessionHooks{}), get("/x")).Body.String() == c.body, "positive control: no filter")
			for name, h := range filterSessions(gateway.NewFilter(&panFilter{})) {
				w := do(filterProxy(t, u, h), get("/x"))
				assert.NotContains(t, w.Body.String(), testPAN, name)
				if c.format == "" {
					assert.Equal(t, strings.ReplaceAll(c.body, testPAN, "[pan]"), w.Body.String(), name)
				} else {
					assert.Equal(t, "werbot: response format "+c.format+" cannot be masked", refusedAnswerOf(t, w), name)
				}
			}
		})
	}
}

// An image without a body keeps its status and headers under the filter.
func TestOutputFilterImageWithoutBody(t *testing.T) {
	for _, c := range []struct {
		name, method string
		status       int
		length       []string
	}{
		{"head", http.MethodHead, http.StatusOK, []string{"4096"}},
		{"not modified", http.MethodGet, http.StatusNotModified, nil},
		{"empty", http.MethodGet, http.StatusOK, []string{"0"}},
		{"empty without a length", http.MethodGet, http.StatusOK, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header()["Content-Type"], w.Header()["Etag"] = []string{"image/png"}, []string{`"1"`}
				if c.length != nil {
					w.Header()["Content-Length"] = c.length
				}
				w.WriteHeader(c.status)
				_ = http.NewResponseController(w).Flush() // without a length: chunked
			})
			for name, h := range filterSessions(gateway.NewFilter(&panFilter{})) {
				w := do(filterProxy(t, u, h), request(c.method, "/x"))
				assert.Equal(t, c.status, w.Code, name)
				assert.Equal(t, `"1"`, w.Header().Get("Etag"), name)
				if c.status == http.StatusOK { // the test's server sends no type with a 304
					assert.Equal(t, "image/png", w.Header().Get("Content-Type"), name)
				}
				if c.length != nil {
					assert.Equal(t, c.length, w.Header()["Content-Length"], name)
				}
				assert.Empty(t, w.Body.String(), name)
			}
		})
	}
}

// An image is looked at as a whole head, however slowly it comes, and is on its
// way to the client while the application still sends it.
func TestOutputFilterImageSlow(t *testing.T) {
	filter := gateway.NewFilter(&panFilter{})
	resp := func(body string) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"image/png"}},
			Body: io.NopCloser(iotest.OneByteReader(strings.NewReader(body))), Request: get("/x")}
	}
	short := resp(pngHead)
	require.NoError(t, newAnswerMask(nil, gateway.SessionHooks{Filter: filter}).of(&inbound{}).apply(short))
	got, err := io.ReadAll(short.Body)
	require.NoError(t, err)
	assert.Equal(t, pngHead, string(got), "shorter than the head")
	text := resp("BM" + testPAN)
	require.Error(t, newAnswerMask(nil, gateway.SessionHooks{Filter: filter}).of(&inbound{}).apply(text))
	require.NoError(t, text.Body.Close())

	first, rest := pngHead+strings.Repeat("\x00", sniffLen), strings.Repeat("\x01", sniffLen)
	release := make(chan struct{})
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = io.WriteString(w, first)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
		_, _ = io.WriteString(w, rest)
	})
	front := httptest.NewServer(filterProxy(t, u, gateway.SessionHooks{Filter: filter}))
	t.Cleanup(front.Close)
	client := &http.Client{Timeout: 5 * time.Second}
	res, err := client.Get(front.URL)
	require.NoError(t, err)
	defer res.Body.Close() //nolint:errcheck // test connection
	head := make([]byte, len(first))
	_, err = io.ReadFull(res.Body, head)
	require.NoError(t, err, "the start arrives while the application holds the rest")
	assert.True(t, string(head) == first)
	close(release)
	got, err = io.ReadAll(res.Body)
	require.NoError(t, err)
	assert.True(t, string(got) == rest)
}

// An image that breaks off is as long as what came, and its querylog line says so.
func TestOutputFilterImageCutOff(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		c, bw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		_, _ = bw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: image/png\r\nContent-Length: 100\r\n\r\n" + pngHead)
		_ = bw.Flush()
		_ = c.Close()
	})
	p, rec := l3Proxy(t, u, "grafana", &policy{rule: allowAll}, gateway.SessionHooks{Filter: gateway.NewFilter(&panFilter{})}, Config{})
	assert.Equal(t, pngHead, do(p, get("/x")).Body.String())
	require.NoError(t, p.Close())
	assert.Contains(t, eventText(t, rec.Events()[0]), `"error":"truncated"`)
}

// The trailers of an image are dropped under the filter with their names, as
// those of a filtered answer are, announced or not, and whether they come with
// the head the filter looks at or after it.
func TestOutputFilterImageTrailers(t *testing.T) {
	for size, body := range map[string]string{"short": pngHead, "long": pngHead + strings.Repeat("\x01", 64<<10)} {
		t.Run(size, func(t *testing.T) {
			u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "image/png")
				w.Header().Set("Trailer", "X-Sum")
				_, _ = io.WriteString(w, body)
				w.Header().Set("X-Sum", testPAN)
				w.Header().Set(http.TrailerPrefix+"X-Late", testPAN)
			})
			got := headersOfAnswer(t, filterProxy(t, u, gateway.SessionHooks{}), false)
			assert.Equal(t, []string{testPAN, testPAN}, append(got["X-Sum"], got["X-Late"]...), "positive control: no filter")
			for name, h := range filterSessions(gateway.NewFilter(&panFilter{})) {
				got = headersOfAnswer(t, filterProxy(t, u, h), false)
				assert.Equal(t, "image/png", got.Get("Content-Type"), name)
				assert.NotContains(t, got, "X-Sum", name)
				assert.NotContains(t, got, "X-Late", name)
			}
		})
	}
}
