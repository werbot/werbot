package httpproxy

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mask"
)

// An application may lose the white space at the ends of a credential, on the
// way to it or in its answer. An agent sees no form of it, in a header or in a
// body, whatever protocol the application speaks.
func TestCredentialMaskedAsSent(t *testing.T) {
	const value = "marker-cap-7c"
	key := func(r *http.Request) string { return r.Header.Get("X-Key") }
	bearer := func(r *http.Request) string { return r.Header.Get("Authorization") }
	password := func(r *http.Request) string { _, p, _ := r.BasicAuth(); return p }
	cookie := func(r *http.Request) string {
		c, err := r.Cookie("sid")
		if err != nil {
			return ""
		}
		return c.Value
	}
	for name, c := range map[string]struct {
		kind, secret string
		read         func(*http.Request) string // the credential as the application gets it
	}{
		"headers, space after":     {"headers", `{"X-Key":"` + value + ` "}`, key},
		"headers, space before":    {"headers", `{"X-Key":"  ` + value + `"}`, key},
		"api_key, space after":     {"api_key", value + " ", bearer},
		"basic, space after":       {"basic", `{"username":"u","password":"` + value + ` "}`, password},
		"cookie, space after":      {"cookie", "sid=" + value + " ", cookie},
		"cookie, quoted space":     {"cookie", `sid="` + value + ` "`, cookie},
		"cookie, line break after": {"cookie", "sid=" + value + "\n", cookie},
	} {
		for _, scheme := range []string{"http", "h2c"} {
			t.Run(name+" "+scheme, func(t *testing.T) {
				u := newH2CUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/plain")
					w.Header().Set("X-Echo", c.read(r))
					_, _ = io.WriteString(w, "got <"+c.read(r)+">")
				}))
				secret := gateway.Secret{Kind: c.kind, Value: []byte(c.secret)}
				ask := func(h gateway.SessionHooks) (header, body string) {
					h.Mask = func(b []byte) []byte { return mask.Bytes(b, secret.Values(), true) } // as the pipeline does
					p, _ := l3Proxy(t, u, "", &policy{rule: allowAll}, h, Config{Injection: InjectionFor(secret), Upstream: mustURL(t, scheme+"://app.example.test:80")})
					body = do(p, get("/x")).Body.String()
					return headersOfAnswer(t, p, false).Get("X-Echo"), body
				}
				header, body := ask(gateway.SessionHooks{})
				assert.True(t, strings.Contains(header, value) && strings.Contains(body, value), "positive control: a person")
				header, body = ask(agentHooks(nil))
				leaks(t, header+body)
				assert.True(t, strings.Contains(header, masked) && strings.Contains(body, masked), "an agent gets the mask in its place")
			})
		}
	}
}

// A credential with a line break at its end is no header value: no session
// opens, and the error does not repeat it.
func TestCredentialLineBreakRefused(t *testing.T) {
	s, _ := session(newUpstream(t, nil).srv)
	for kind, value := range map[string]string{
		"headers": `{"X-Key":"%"}`, "api_key": "%", "basic": `{"username":"u","password":"%"}`,
	} {
		for end, ok := range map[string]bool{"": true, "\n": false, "\r\n": false} {
			if kind != "api_key" { // the others are JSON
				end = strings.NewReplacer("\r", `\r`, "\n", `\n`).Replace(end)
			}
			secret := gateway.Secret{Kind: kind, Value: []byte(strings.Replace(value, "%", "marker"+end, 1))}
			_, err := New(s, Config{Guard: freeGuard(t, s), Upstream: plainUpstream(), Injection: InjectionFor(secret)})
			if ok {
				require.NoError(t, err, "positive control: %s", kind)
				continue
			}
			require.Error(t, err, kind)
			leaks(t, err.Error())
		}
	}
}
