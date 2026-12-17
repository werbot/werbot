package httpproxy

import (
	"net/http"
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
