package mcpremote

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

// lateBody is a body that arrives after a pause.
type lateBody struct {
	io.Reader
	pause time.Duration
}

func (b *lateBody) Read(p []byte) (int, error) {
	time.Sleep(b.pause)
	b.pause = 0
	return b.Reader.Read(p)
}

// TestTokenEndsWithSlowBody: a call whose token expires while its body arrives does not
// run and gets the challenge of an expired token.
func TestTokenEndsWithSlowBody(t *testing.T) {
	c := newCall(1, "run_status", map[string]any{})
	synctest.Test(t, func(t *testing.T) {
		token := validToken() // for ten minutes
		calls := 0
		g := newGuard(Config{PublicURL: publicURL, WebURL: webURL}, &fakeVerifier{tokens: map[string]Token{rawGood: token}},
			http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
		g.allow = func(*http.Request, string) (bool, error) { return true, nil }
		for _, late := range []bool{false, true} {
			pause := time.Until(token.Expiry) - time.Second
			if late {
				pause = time.Until(token.Expiry)
			}
			r := httptest.NewRequest(http.MethodPost, "/mcp", &lateBody{strings.NewReader(c.body), pause})
			for k, v := range c.header {
				r.Header.Set(k, v)
			}
			r.Header.Set("Authorization", "Bearer "+rawGood)
			res := httptest.NewRecorder()
			g.ServeHTTP(res, r)
			assert.Equal(t, 1, calls, "the token has expired: %t", late)
			if late {
				assert.Equal(t, http.StatusUnauthorized, res.Code)
				assert.Contains(t, res.Header().Get("WWW-Authenticate"), `error="invalid_token"`)
			}
		}
	})
}
