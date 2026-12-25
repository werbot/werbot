package httpproxy

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// A person's session with a cookie credential hides the injected cookie in
// Set-Cookie and nothing else: the credential and the assertion elsewhere, the
// body and the status text of an upgrade are the application's. The application
// gets the injected value.
func TestPersonCookieCredential(t *testing.T) {
	const value, assertion = "marker-cookie-5b1d", "marker-assertion-77aa"
	const setCookie = "Set-Cookie: sid=marker-renewed-9e2c; Path=/; HttpOnly\r\nSet-Cookie: lang=en; Path=/\r\nSet-Cookie: note=" + value + "\r\nX-Debug: " + value + " " + assertion + "\r\n"
	for name, c := range map[string]struct{ status, headers, body string }{
		"answer":  {"HTTP/1.1 200 OK", "Content-Type: text/plain\r\nContent-Length: 40\r\n", value + " " + assertion},
		"upgrade": {"HTTP/1.1 101 " + value, "Connection: Upgrade\r\nUpgrade: websocket\r\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
				conn, bw, err := http.NewResponseController(w).Hijack()
				if err != nil {
					return
				}
				_, _ = bw.WriteString(c.status + "\r\n" + c.headers + setCookie + "\r\n" + c.body)
				_ = bw.Flush()
				_ = conn.Close()
			})
			p, _ := l3Proxy(t, u, "grafana", &policy{rule: allowAll}, gateway.SessionHooks{}, Config{AllowWebSocket: true,
				JWT: true, Assertion: func() (string, error) { return assertion, nil },
				Injection: InjectionFor(gateway.Secret{Kind: "cookie", Value: []byte("sid=" + value)})})
			srv := httptest.NewServer(p)
			t.Cleanup(srv.Close)
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			require.NoError(t, err)
			defer conn.Close() //nolint:errcheck // test connection
			req := "GET /x HTTP/1.1\r\nHost: app.example.test\r\nCookie: sid=[masked]; lang=en\r\n"
			if name == "upgrade" {
				req += "Connection: Upgrade\r\nUpgrade: websocket\r\n"
			}
			_, err = io.WriteString(conn, req+"\r\n")
			require.NoError(t, err)
			res, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			defer res.Body.Close() //nolint:errcheck // test connection
			body, err := io.ReadAll(res.Body)
			require.NoError(t, err)

			got := res.Header["Set-Cookie"]
			require.Len(t, got, 3)
			assert.Equal(t, []string{"sid=[masked]; Path=/; HttpOnly", "lang=en; Path=/"}, got[:2])
			assert.True(t, got[2] == "note="+value, "a cookie of another name is as sent")
			assert.True(t, res.Header.Get("X-Debug") == value+" "+assertion, "another header is as sent")
			assert.True(t, string(body) == c.body, "the body is as sent")
			assert.True(t, "HTTP/1.1 "+res.Status == c.status, "the status text is as sent")
			assert.True(t, u.last(t).Header.Get("Cookie") == "lang=en; sid="+value, "the application gets the injected value")
		})
	}
}
