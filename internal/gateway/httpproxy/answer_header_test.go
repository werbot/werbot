package httpproxy

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// headerProxy is a proxy to u for a session with hooks h that injects
// sessionSecret, of a preset without secret fields.
func headerProxy(t *testing.T, u *upstream, h gateway.SessionHooks) *Proxy {
	t.Helper()
	p, _ := l3Proxy(t, u, "grafana", &policy{rule: allowAll}, h, Config{AllowWebSocket: true,
		Injection: InjectionFor(gateway.Secret{Kind: "api_key", Value: []byte(sessionSecret)})})
	return p
}

// headersOfAnswer asks p over a connection and returns every header a client
// gets: those of 1xx answers, of the answer and its trailers.
func headersOfAnswer(t *testing.T, p *Proxy, upgrade bool) http.Header {
	t.Helper()
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	all := http.Header{}
	add := func(h http.Header) {
		for k, vs := range h {
			all[k] = append(all[k], vs...)
		}
	}
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{Got1xxResponse: func(_ int, h textproto.MIMEHeader) error {
		add(http.Header(h))
		return nil
	}})
	if upgrade {
		c, res, err := websocket.Dial(ctx, wsURL(srv), nil) //nolint:bodyclose // it is the connection, closed below
		require.NoError(t, err)
		_ = c.CloseNow()
		add(res.Header)
		return all
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/x", nil)
	require.NoError(t, err)
	res, err := (&http.Transport{DisableKeepAlives: true}).RoundTrip(r)
	require.NoError(t, err)
	defer res.Body.Close()                               //nolint:errcheck // test connection
	if res.StatusCode != http.StatusSwitchingProtocols { // else it is the connection
		_, err = io.Copy(io.Discard, res.Body)
		require.NoError(t, err)
	}
	add(res.Header)
	add(res.Trailer)
	return all
}

// The session's credential is masked for an agent wherever a header can carry
// it, whether or not the organization masks output, and nothing else is: a
// person gets the header as the application sent it.
func TestSessionMaskHeaders(t *testing.T) {
	streamed := func(ctype, trailer string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", ctype)
			w.Header().Set("Trailer", "Grpc-Status")
			_, _ = io.WriteString(w, pngHead)
			w.Header().Set("Grpc-Status", "7")
			w.Header().Set(http.TrailerPrefix+"Grpc-Message", trailer) // not announced
		}
	}
	with := func(status int, name, value string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(name, value)
			w.WriteHeader(status)
			if status != http.StatusNoContent {
				_, _ = io.WriteString(w, "{}")
			}
		}
	}
	cases := []struct {
		name    string
		header  string // the header that carries the credential
		value   string // as the application sends it, "%" for the credential
		handler func(value string) http.HandlerFunc
	}{
		{"set-cookie", "Set-Cookie", "sid=%; Path=/; HttpOnly", func(v string) http.HandlerFunc { return with(200, "Set-Cookie", v) }},
		{"location", "Location", "https://other.example.test/cb?t=%", func(v string) http.HandlerFunc { return with(302, "Location", v) }},
		{"location of the application", "Location", "/cb?t=%", func(v string) http.HandlerFunc { return with(302, "Location", v) }},
		{"custom", "X-Token", "Bearer %", func(v string) http.HandlerFunc { return with(500, "X-Token", v) }},
		{"without a body", "X-Token", "%", func(v string) http.HandlerFunc { return with(204, "X-Token", v) }},
		{"1xx", "Link", "</a?t=%>; rel=preload", func(v string) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Link", v)
				w.WriteHeader(http.StatusEarlyHints)
				w.Header().Del("Link")
			}
		}},
		{"streamed answer", "X-Token", "%", func(v string) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "image/png")
				w.Header().Set("X-Token", v)
				_, _ = io.WriteString(w, pngHead)
			}
		}},
		{"trailer", "Grpc-Message", "no %", func(v string) http.HandlerFunc { return streamed("application/grpc", v) }},
		{"trailer of an image", "Grpc-Message", "no %", func(v string) http.HandlerFunc { return streamed("image/png", v) }},
		{"upgrade", "X-Token", "%", func(v string) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Token", v)
				echoWS(w, r)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sent := strings.ReplaceAll(c.value, "%", sessionSecret)
			u := newUpstream(t, c.handler(sent))
			get := func(h gateway.SessionHooks) http.Header {
				return headersOfAnswer(t, headerProxy(t, u, h), c.name == "upgrade")
			}
			got := get(gateway.SessionHooks{Mask: hideSession}) // positive control: a person
			assert.True(t, got.Get(c.header) == sent, "a person gets the header as sent")
			for name, h := range map[string]gateway.SessionHooks{"output masked": agentHooks(hideSession), "output not masked": agentHooks(nil)} {
				got = get(h)
				assert.Equal(t, []string{strings.ReplaceAll(c.value, "%", masked)}, got[c.header], name)
				for _, vs := range got {
					for _, v := range vs {
						leaks(t, v)
					}
				}
				if c.header == "Grpc-Message" {
					assert.Equal(t, "7", got.Get("Grpc-Status"), "the other trailers pass")
				}
			}
		})
	}
}

// The credential is masked before a redirect to the application itself is
// turned to the client's address: writing it anew escapes the value.
func TestSessionMaskOwnLocation(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://app.example.test/cb/"+sessionSecret)
		w.WriteHeader(http.StatusFound)
	})
	person := do(headerProxy(t, u, gateway.SessionHooks{}), get("/x")).Header().Get("Location")
	assert.True(t, strings.HasPrefix(person, "https://grafana.apps.example.test/cb/marker"), "positive control: a person")
	agent := do(headerProxy(t, u, agentHooks(hideSession)), get("/x")).Header().Get("Location")
	assert.Equal(t, "https://grafana.apps.example.test/cb/[masked]", agent)
}

// Only the credential is masked in a header, not what looks like one: a
// client needs the application's CSRF cookie and the token of a redirect.
func TestSessionMaskKeepsOtherTokens(t *testing.T) {
	const cookie, location = "csrf_token=Zx81kQ27vBqq93; Path=/", "/cb?token=Zx81kQ27vBqq93"
	assert.NotEqual(t, cookie, string(hideSession([]byte(cookie))), "the output mask would damage it")
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Set-Cookie", cookie)
		w.Header().Set("Location", location)
		w.Header()["X-Several"] = []string{"a", sessionSecret}
		w.WriteHeader(http.StatusFound)
	})
	got := headersOfAnswer(t, headerProxy(t, u, agentHooks(hideSession)), false)
	assert.Equal(t, cookie, got.Get("Set-Cookie"))
	assert.Equal(t, location, got.Get("Location"))
	assert.Equal(t, []string{"a", masked}, got["X-Several"], "every value of a name is masked on its own")
}

// An application may send the injected cookie back in Set-Cookie. A client that
// keeps the masked one and returns it still reaches the application with the
// real value, once.
func TestMaskedCookieComesBack(t *testing.T) {
	const value = "marker-cookie-5b1d"
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Set-Cookie", "sid="+value+"; Path=/")
	})
	for name, h := range map[string]gateway.SessionHooks{"person": {}, "agent": agentHooks(hideSession)} {
		t.Run(name, func(t *testing.T) {
			p, _ := l3Proxy(t, u, "grafana", &policy{rule: allowAll}, h,
				Config{Injection: InjectionFor(gateway.Secret{Kind: "cookie", Value: []byte("sid=" + value)})})
			var sent string // by the client, to the proxy
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent = r.Header.Get("Cookie")
				p.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			jar, err := cookiejar.New(nil)
			require.NoError(t, err)
			client := &http.Client{Jar: jar}
			for range 2 {
				res, err := client.Get(srv.URL)
				require.NoError(t, err)
				_ = res.Body.Close()
				assert.True(t, u.last(t).Header.Get("Cookie") == "sid="+value, "the application gets the real cookie, once")
			}
			assert.True(t, sent == "sid="+masked, "the client returned the cookie it got")
		})
	}
}

// The name of a format in a refusal is a header value too.
func TestRefusalMasksCredential(t *testing.T) {
	u := answering(t, http.StatusOK, map[string]string{"Content-Type": "text/plain", "Content-Encoding": sessionSecret}, "x")
	person := do(headerProxy(t, u, gateway.SessionHooks{}), get("/x"))
	assert.Equal(t, "x", person.Body.String(), "positive control: a person")
	p := headerProxy(t, u, agentHooks(hideSession))
	assert.Equal(t, "werbot: response format [masked] cannot be masked", refusedAnswerOf(t, do(p, get("/x"))))
}

// An application may renew an injected cookie: the value under its name is a
// secret of the session, too, whatever it is now, for a person as for an agent.
// Every other cookie and the attributes stay as they are.
func TestRenewedCookieMasked(t *testing.T) {
	const renewed = "marker-renewed-9e2c"
	const attrs = "; Path=/; Expires=Wed, 01 Jan 2031 00:00:00 GMT; HttpOnly; SameSite=Lax"
	cases := []struct{ name, sent, want string }{
		{"renewed", "sid=" + renewed + attrs, "sid=[masked]" + attrs},
		{"another injected one", "csrf=" + renewed, "csrf=[masked]"},
		{"a name that holds a credential value", "admin_session=" + renewed + attrs, "[masked]_session=[masked]" + attrs},
		{"removed", "sid=; Max-Age=0", "sid=[masked]; Max-Age=0"},
		{"spaces about the name", " sid =" + renewed + "; Path=/", "sid=[masked]; Path=/"},
		{"no name of its own", "sid:" + renewed + "; Path=/", "sid=[masked]"},
		{"no name at all", "sid-" + renewed, "sid=[masked]"},
		{"a value past its semicolon", `sid="a;` + renewed + `"; Path=/`, "sid=[masked]"},
		{"a value that cannot be read", `sid={"a":"` + renewed + `"}; Path=/`, "sid=[masked]"},
		{"a longer name", "sid2=abc" + attrs, "sid2=abc" + attrs},
		{"a longer name with a value that cannot be read", `sid2={"a":1}` + attrs, `sid2={"a":1}` + attrs},
		{"a shorter name", "si=abc", "si=abc"},
		{"another letter case", "SID=abc", "SID=abc"},
		{"the name as a value", "theme=sid; Path=/", "theme=sid; Path=/"},
		{"another one that is unreadable", "theme", "theme"},
	}
	var sent []string
	for _, c := range cases {
		sent = append(sent, c.sent)
	}
	places := map[string]http.HandlerFunc{
		"final": func(w http.ResponseWriter, _ *http.Request) { w.Header()["Set-Cookie"] = sent },
		"1xx": func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["Set-Cookie"] = sent
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Del("Set-Cookie")
		},
		"trailer": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(w, pngHead)
			_ = http.NewResponseController(w).Flush() // an answer of a known length has no trailers
			w.Header()[http.TrailerPrefix+"Set-Cookie"] = sent
		},
	}
	for place, handler := range places {
		t.Run(place, func(t *testing.T) {
			u := newUpstream(t, handler)
			get := func(h gateway.SessionHooks) []string {
				p, _ := l3Proxy(t, u, "grafana", &policy{rule: allowAll}, h,
					Config{Injection: InjectionFor(gateway.Secret{Kind: "cookie", Value: []byte("sid=marker-old-1; csrf=marker-old-2; user=admin; admin_session=marker-old-3")})})
				return headersOfAnswer(t, p, false)["Set-Cookie"]
			}
			person, agent := get(gateway.SessionHooks{Mask: hideSession}), get(agentHooks(nil))
			require.Len(t, person, len(cases))
			require.Len(t, agent, len(cases))
			for i, c := range cases {
				// the other credential values are hidden from an agent only
				assert.Equal(t, strings.Replace(c.want, "[masked]_session", "admin_session", 1), person[i], c.name)
				assert.Equal(t, c.want, agent[i], c.name)
			}
		})
	}
	// HTTP/2 can pass on the space that an HTTP/1.1 reader trims
	set := secretSet{cookies: []*http.Cookie{{Name: "sid"}}} //nolint:gosec // the name of a request cookie
	assert.Equal(t, "sid=[masked]", set.setCookie(" sid:"+renewed))
}
