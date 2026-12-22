package httpproxy

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// A credential value shorter than mask.MinSecretLen is masked where it is a
// whole JSON or form value, and left in ordinary text, the path and longer
// words (as Secret.Redact keeps such a value).
func TestShortCredentialMasksWholeFieldOnly(t *testing.T) {
	sec := gateway.Secret{Kind: "headers", Value: []byte(`{"X-Org":"ab"}`)}
	cases := []struct{ name, ctype, body, want string }{
		{"json value", "application/json", `{"org":"ab","note":"cab and abc"}`, `{"note":"cab and abc","org":"[masked]"}`},
		{"form value", "application/x-www-form-urlencoded", "org=ab&n=cab", "n=cab&org=%5Bmasked%5D"},
		{"text", "text/plain", "ab cab", "ab cab"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			u := newUpstream(t, nil)
			p, rec := loggedProxy(t, u, Config{LogBodies: true, Injection: InjectionFor(sec)})
			require.Equal(t, http.StatusOK, do(p, post("/ab/x", c.ctype, c.body)).Code)
			e := lines(t, p, rec)[0]
			assert.Equal(t, c.want, e.Body)
			assert.Equal(t, "POST /ab/x", e.Text, "the path keeps a short value")
		})
	}
}

// Only a headers credential keeps a short value in free text; any other kind
// is masked at any length (as Secret.Redact does).
func TestShortNonHeadersCredentialMaskedEverywhere(t *testing.T) {
	sec := gateway.Secret{Kind: "basic", Value: []byte(`{"username":"user","password":"pw1"}`)}
	u := newUpstream(t, nil)
	p, rec := loggedProxy(t, u, Config{LogBodies: true, Injection: InjectionFor(sec)})
	require.Equal(t, http.StatusOK, do(p, post("/x/pw1", "text/plain", "has pw1 inside")).Code)
	e := lines(t, p, rec)[0]
	assert.Equal(t, "POST /x/[masked]", e.Text)
	assert.Equal(t, "/x/[masked]", e.Path)
	assert.Equal(t, "has [masked] inside", e.Body)
}

// The secret fields of the preset are masked in the logged body of a request,
// a person's too, with the secret-named keys and the credential value. The
// upstream gets the body as it was sent, and no answer is logged.
func TestRequestBodyLogMasked(t *testing.T) {
	const wss = "marker-wss-90ab"
	sec := gateway.Secret{Kind: "api_key", Value: []byte("marker-credential-77")}
	cases := []struct{ name, ctype, body, want string }{
		{"json", "application/json", `{"wss_url":"` + wss + `","a":{"password":"` + wss + `"},"note":"marker-credential-77","n":1}`,
			`{"a":{"password":"[masked]"},"n":1,"note":"[masked]","wss_url":"[masked]"}`},
		{"json cut off", "application/json", `{"wss_url":"` + wss, Masked},
		{"form", "application/x-www-form-urlencoded", "wss_url=" + wss + "&a=b", "a=b&wss_url=%5Bmasked%5D"},
		{"text that is json", "text/plain", `{"wss_url":"` + wss + `","n":1}`, `{"wss_url":"[masked]","n":1}`},
		{"text that breaks after a secret field", "text/plain", `{"wss_url":"` + wss + `"} end`, Masked},
		{"text that is json past the bound", "text/plain", `{"wss_url":"` + wss + `","n":"` + strings.Repeat("a", MaxLogBody) + `"}`, Masked},
		{"text", "text/plain", "marker-credential-77 [1]", "[masked] [1]"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got atomic.Value
			u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				got.Store(string(b))
				_, _ = io.WriteString(w, `{"root_password":"marker-answer-12"}`)
			})
			p, rec := loggedProxy(t, u, Config{LogBodies: true, Injection: InjectionFor(sec), MaskJSON: hetznerPaths(t)})
			require.Equal(t, http.StatusOK, do(p, post("/v1/servers", c.ctype, c.body)).Code)
			assert.True(t, got.Load() == c.body, "the upstream got the body as sent")
			e := lines(t, p, rec)[0]
			assert.Equal(t, c.want, e.Body)
			line, err := json.Marshal(e)
			require.NoError(t, err)
			leaks(t, string(line))
		})
	}
}
