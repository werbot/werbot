package httpproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// The headers of SetHeaders replace those of the client and of the credential;
// the assertion replaces both in the header the application reads it from.
func TestSetHeaders(t *testing.T) {
	u := newUpstream(t, nil)
	p := proxyTo(t, u, Config{
		Injection:  InjectionFor(gateway.Secret{Kind: "headers", Value: []byte(`{"X-User":"credential","Authorization":"credential"}`)}),
		SetHeaders: http.Header{"X-User": {"alice"}},
		JWT:        true, JWTHeader: "Authorization", Assertion: func() (string, error) { return "assertion-value", nil },
	})
	for range 2 { // what one request sets does not add up in the next
		r := get("/")
		r.Header["X-User"], r.Header["Authorization"] = []string{"client", "client"}, []string{"Bearer client"}
		r.Header.Set(AssertionHeader, "client")
		require.Equal(t, http.StatusOK, do(p, r).Code)
		got := u.last(t).Header
		assert.Equal(t, []string{"alice"}, got["X-User"])
		assert.Equal(t, []string{"Bearer assertion-value"}, got["Authorization"])
		assert.Empty(t, got[AssertionHeader], "only one header carries the assertion")
	}
}

// A header the proxy strips does not arrive as a trailer either, nor is it
// announced as one.
func TestStripTrailers(t *testing.T) {
	var body string
	u := newUpstream(t, func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
	})
	p := proxyTo(t, u, Config{StripExtra: []string{"X-User"}, SetHeaders: http.Header{"X-User": {"alice"}}})
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	status, _ := send(t, srv, "POST /x HTTP/1.1\r\nHost: app.example.test\r\nTransfer-Encoding: chunked\r\n"+
		"Trailer: X-Checksum, X-User, x_user, X-Remote-User\r\n\r\n2\r\nhi\r\n0\r\nX-User: client\r\nx_user: client\r\nX-Remote-User: client\r\n\r\n")
	require.Equal(t, http.StatusOK, status)
	got := u.last(t)
	assert.Equal(t, "hi", body, "positive control: the body arrives")
	assert.Equal(t, []string{"alice"}, got.Header["X-User"])
	assert.Contains(t, got.Trailer, "X-Checksum", "positive control: another trailer is announced")
	assert.Len(t, got.Trailer, 1)
}

// marks are the headers of h that are the mark or name an approval, in any
// spelling, an announced one without a value too.
func marks(h http.Header) http.Header {
	found := http.Header{}
	for k, vs := range h {
		if slices.Contains([]string{"werbot-answer", "werbot-approval"}, strings.ToLower(strings.ReplaceAll(k, "_", "-"))) {
			found[k] = vs
		}
	}
	return found
}

// Every answer the proxy writes itself has the mark, in JSON and in plain text.
func TestOwnAnswersMarked(t *testing.T) {
	empty := SharedLimiter(uuid.New(), Budget{PerHour: 1})
	_, _ = empty.Allow(time.Now())
	silent := func(w http.ResponseWriter, _ *http.Request) {
		c, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = c.Close()
		}
	}
	gzip := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Werbot-Answer", "application")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "x")
	}
	failing := Config{JWT: true, Assertion: func() (string, error) { return "", assert.AnError }}
	upgrade := request(http.MethodGet, "/ws")
	upgrade.Header.Set("Connection", "Upgrade")
	upgrade.Header.Set("Upgrade", "websocket")
	foreign := request(http.MethodPost, "/x")
	foreign.Header.Set("Origin", "https://other.example.test")
	large := httptest.NewRequest(http.MethodPost, frontURL+"/v2/droplets/1/actions", strings.NewReader(strings.Repeat("x", MaxPolicyBody+1)))
	for name, c := range map[string]struct {
		rule   rule
		hooks  gateway.SessionHooks
		cfg    Config
		answer http.HandlerFunc
		r      *http.Request
		status int
	}{
		"policy":               {rule: denyClass("write"), r: request(http.MethodPost, "/x"), status: 403},
		"approval unavailable": {rule: askFor("write"), hooks: agentHooks(nil), r: request(http.MethodPost, "/x"), status: 503},
		"body too large":       {rule: allowAll, r: large, status: 413},
		"websocket refused":    {r: upgrade, status: 403},
		"foreign origin":       {r: foreign, status: 403},
		"ambiguous path":       {rule: allowAll, r: request(http.MethodGet, "/a%2Fb"), status: 400},
		"no assertion":         {cfg: failing, r: request(http.MethodGet, "/x"), status: 503},
		"budget":               {cfg: Config{Budget: empty}, r: request(http.MethodGet, "/x"), status: 429},
		"no upstream":          {answer: silent, r: request(http.MethodGet, "/x"), status: 502},
		"unmaskable answer":    {rule: allowAll, hooks: agentHooks(hideSession), answer: gzip, r: request(http.MethodGet, "/x"), status: 502},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := l3Proxy(t, newUpstream(t, c.answer), "digitalocean", &policy{rule: c.rule}, c.hooks, c.cfg)
			w := do(p, c.r)
			require.Equal(t, c.status, w.Code)
			assert.Equal(t, http.Header{"Werbot-Answer": {"gateway"}}, marks(w.Header()))
		})
	}
}

// The application cannot mark an answer as the gateway's nor name an approval,
// whoever asks and wherever a header can stand; an agent does not find the credential there
// either.
func TestApplicationMarkRemoved(t *testing.T) {
	const custom = "kept " + sessionSecret // in X-Custom
	const over2 = "101 over HTTP/2"        // an informational answer there, not an upgrade
	forge := func(h http.Header) {
		for i, k := range []string{"Werbot-Answer", "werbot-answer", "WERBOT_ANSWER", "Werbot_Answer", "Werbot-Approval", "werbot_approval"} {
			h[k] = []string{"gateway", "gateway"}[:1+i%2]
		}
		h["X-Custom"] = []string{custom}
	}
	informational := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			forge(w.Header())
			w.WriteHeader(code)
			clear(w.Header())
		}
	}
	places := map[string]http.HandlerFunc{
		"final": func(w http.ResponseWriter, _ *http.Request) { forge(w.Header()); w.WriteHeader(http.StatusForbidden) },
		"1xx":   informational(http.StatusEarlyHints),
		over2:   informational(http.StatusSwitchingProtocols),
		"announced trailer": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			w.Header()["Trailer"] = []string{"Werbot-Answer", "Werbot_answer", "Werbot-Approval", "X-Custom"}
			_, _ = io.WriteString(w, "\x89PNG\r\n\x1a\n\x00\x00")
			w.Header()["Werbot-Answer"], w.Header()["Werbot_answer"] = []string{"gateway"}, []string{"gateway"}
			w.Header().Set("Werbot-Approval", "ap-1")
			w.Header().Set("X-Custom", custom)
		},
		"trailer": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(w, "\x89PNG\r\n\x1a\n\x00\x00")
			_ = http.NewResponseController(w).Flush() // an answer of a known length has no trailers
			for _, k := range []string{"Werbot-Answer", "Werbot_answer", "Werbot-Approval"} {
				w.Header().Set(http.TrailerPrefix+k, "gateway")
			}
			w.Header().Set(http.TrailerPrefix+"X-Custom", custom)
		},
		"upgrade": func(w http.ResponseWriter, r *http.Request) { forge(w.Header()); echoWS(w, r) },
	}
	for place, answer := range places {
		u, scheme := newUpstream(t, answer), "http"
		if place == over2 {
			u, scheme = newH2CUpstream(t, answer), "h2c"
		}
		for who, c := range map[string]struct {
			hooks gateway.SessionHooks
			want  string
		}{"person": {gateway.SessionHooks{}, custom}, "agent": {agentHooks(hideSession), "kept " + masked}} {
			t.Run(place+" "+who, func(t *testing.T) {
				p, _ := l3Proxy(t, u, "grafana", &policy{rule: allowAll}, c.hooks, Config{AllowWebSocket: true, Upstream: mustURL(t, scheme+"://app.example.test:80"),
					Injection: InjectionFor(gateway.Secret{Kind: "api_key", Value: []byte(sessionSecret)})})
				got := headersOfAnswer(t, p, place == "upgrade")
				assert.True(t, len(got["X-Custom"]) == 1 && got.Get("X-Custom") == c.want, "another header passes, without the credential for an agent")
				assert.Empty(t, marks(got))
			})
		}
	}
}
