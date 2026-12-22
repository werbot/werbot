package httpproxy

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// The status line of an upgrade is written with the application's own text,
// which an agent does not get.
func TestUpgradeStatusText(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		c, bw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		_, _ = bw.WriteString("HTTP/1.1 101 " + sessionSecret + "\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_ = bw.Flush()
		_ = c.Close()
	})
	statusLine := func(h gateway.SessionHooks) string {
		srv := httptest.NewServer(headerProxy(t, u, h))
		t.Cleanup(srv.Close)
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		require.NoError(t, err)
		defer c.Close() //nolint:errcheck // test connection
		_, err = io.WriteString(c, "GET /x HTTP/1.1\r\nHost: app.example.test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		require.NoError(t, err)
		line, err := bufio.NewReader(c).ReadString('\n')
		require.NoError(t, err)
		return strings.TrimSpace(line)
	}
	assert.True(t, statusLine(gateway.SessionHooks{}) == "HTTP/1.1 101 "+sessionSecret, "positive control: a person")
	assert.Equal(t, "HTTP/1.1 101 Switching Protocols", statusLine(agentHooks(nil)))
}

// A refusal names the media type without the credential, whatever its letter
// case, to the agent and in the querylog.
func TestRefusalMasksMediaType(t *testing.T) {
	for _, c := range []struct{ name, secret, ctype, want string }{
		{"multipart", "Marker-Cap-7C", "multipart/Marker-Cap-7C; boundary=b", "multipart/[masked]"},
		{"grpc", "Marker-Cap-7C", "application/grpc+Marker-Cap-7C", "application/grpc+[masked]"},
		{"text of no text", "Marker-Cap-7C", "text/Marker-Cap-7C", "text/[masked]"},
		{"a credential with a semicolon", "Marker;Cap-7C", "multipart/Marker;Cap-7C", "multipart/[masked]"},
		{"no credential", "Marker-Cap-7C", "Multipart/Mixed; boundary=b", "multipart/mixed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			const body = "a\x00b"
			u := answering(t, http.StatusOK, map[string]string{"Content-Type": c.ctype}, body)
			cfg := Config{MaskJSON: hetznerPaths(t), Injection: InjectionFor(gateway.Secret{Kind: "api_key", Value: []byte(c.secret)})}
			person, _ := l3Proxy(t, u, "hetzner", &policy{rule: allowAll}, gateway.SessionHooks{}, cfg)
			w := do(person, get("/x"))
			assert.Equal(t, body, w.Body.String(), "positive control: a person")
			assert.True(t, w.Header().Get("Content-Type") == c.ctype, "positive control: a person")

			p, rec := l3Proxy(t, u, "hetzner", &policy{rule: allowAll}, agentHooks(nil), cfg)
			want := "werbot: response format " + c.want + " cannot be masked"
			got := refusalOf(t, do(p, get("/x")), http.StatusBadGateway).Error
			assert.True(t, got == want, "the answer to the agent")
			assert.True(t, lines(t, p, rec)[0].Error == want, "the querylog line")
		})
	}
}

// The assertion Werbot sends to the application is masked like the session's
// credential. Each request has its own.
func TestAssertionMaskedForAgent(t *testing.T) {
	const png = "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"
	echo := map[string]struct {
		header string // that carries it; "" for the body
		h      func(w http.ResponseWriter, assertion string)
	}{
		"final": {"X-Echo", func(w http.ResponseWriter, a string) { w.Header().Set("X-Echo", a) }},
		"1xx": {"Link", func(w http.ResponseWriter, a string) {
			w.Header().Set("Link", a)
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Del("Link")
		}},
		"trailer": {"X-Echo", func(w http.ResponseWriter, a string) {
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Trailer", "X-Echo")
			_, _ = io.WriteString(w, png)
			w.Header().Set("X-Echo", a)
		}},
		"text": {"", func(w http.ResponseWriter, a string) { _, _ = io.WriteString(w, "got "+a) }},
		"json": {"", func(w http.ResponseWriter, a string) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"got":"`+strings.ReplaceAll(a, "/", `\/`)+`"}`)
		}},
	}
	for name, c := range echo {
		t.Run(name, func(t *testing.T) {
			var sent string
			u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				sent = r.Header.Get(AssertionHeader)
				c.h(w, sent)
			})
			ask := func(h gateway.SessionHooks) (got []string) {
				calls := 0
				p, _ := l3Proxy(t, u, "grafana", &policy{rule: allowAll}, h, Config{JWT: true, Assertion: func() (string, error) {
					calls++
					return "marker/assertion/" + strconv.Itoa(calls), nil
				}})
				for i := range 2 {
					if c.header != "" {
						got = append(got, headersOfAnswer(t, p, false).Get(c.header))
					} else {
						got = append(got, do(p, get("/x")).Body.String())
					}
					require.True(t, strings.HasSuffix(sent, strconv.Itoa(i+1)), "each request has its own assertion")
				}
				return got
			}
			for _, v := range ask(gateway.SessionHooks{Mask: hideSession}) {
				assert.True(t, strings.Contains(v, "marker"), "positive control: a person")
			}
			for _, v := range ask(agentHooks(hideSession)) {
				leaks(t, v)
				assert.True(t, strings.Contains(v, masked), "something was masked")
			}
			if c.header != "" { // headers are masked whatever the organization masks
				for _, v := range ask(agentHooks(nil)) {
					assert.True(t, v == masked, "without output masking")
				}
			}
		})
	}
}

// A request adds its assertion to a copy: the set all requests of the session
// share stays as it is, also where its slice has room for one more value.
func TestSecretSetWithKeepsShared(t *testing.T) {
	room := append(make([]string, 0, 4), "one", "two")
	for name, long := range map[string][]string{"room": room, "no room": {"one", "two"}, "empty": nil} {
		t.Run(name, func(t *testing.T) {
			shared := secretSet{long: long, short: []string{"abc"}, longest: 3}
			whole := append([]string(nil), long[:cap(long)]...)
			first, second := shared.with("first"), shared.with("second")
			assert.Equal(t, "[masked] second", first.text("first second"), "positive control: each copy has its own")
			assert.Equal(t, "first [masked]", second.text("first second"))
			assert.Equal(t, secretSet{long: long, short: []string{"abc"}, longest: 3}, shared)
			assert.Equal(t, whole, append([]string(nil), long[:cap(long)]...), "nor is the room written to")
			assert.Same(t, &shared, shared.with(""), "nothing to add")
		})
	}
}
