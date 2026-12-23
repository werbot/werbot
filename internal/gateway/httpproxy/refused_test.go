package httpproxy

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// Config.Refused answers a request whose answer is not passed on, and only that.
func TestRefused(t *testing.T) {
	const zip = "werbot: response format application/zip cannot be masked"
	var got []string
	own := func(w http.ResponseWriter, err error) {
		got = append(got, err.Error())
		w.WriteHeader(http.StatusTeapot)
	}
	h := gateway.SessionHooks{Filter: gateway.NewFilter(&panFilter{})}
	ask := func(u *upstream, cfg Config) (int, string, string) {
		p, rec := loggedProxy(t, u, cfg)
		w := do(p, get("/x"))
		return w.Code, w.Body.String(), lines(t, p, rec)[0].Error
	}
	text := answering(t, http.StatusOK, map[string]string{"Content-Type": "text/plain"}, "a")
	status, _, _ := ask(text, Config{Hooks: h, Refused: own})
	require.Equal(t, http.StatusOK, status, "positive control: an answer that passes")
	status, _, _ = ask(text, Config{Hooks: h, Refused: own, Transport: failingTransport{errors.New("dial")}})
	require.Equal(t, http.StatusBadGateway, status, "not for an upstream that is away")
	require.Empty(t, got)

	archive := answering(t, http.StatusOK, map[string]string{"Content-Type": "application/zip"}, "PK\x03\x04")
	status, body, logged := ask(archive, Config{Hooks: h, Refused: own})
	assert.Equal(t, []any{http.StatusTeapot, "", zip}, []any{status, body, logged})
	assert.Equal(t, []string{zip}, got)

	status, body, logged = ask(archive, Config{Hooks: h}) // site
	assert.Equal(t, []any{http.StatusBadGateway, `{"error":"` + zip + `"}` + "\n", zip}, []any{status, body, logged})
}

// An answer that is read whole and ends before its end is one that broke off for
// the hook and the querylog; an upstream that gave none is unavailable.
func TestAnswerBrokeOff(t *testing.T) {
	var got error
	own := func(w http.ResponseWriter, err error) {
		got = err
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	cut := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("a"))
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	})
	for name, h := range filterSessions(gateway.NewFilter(&panFilter{})) {
		p, rec := loggedProxy(t, cut, Config{Hooks: h, Unavailable: own})
		require.Equal(t, http.StatusServiceUnavailable, do(p, get("/x")).Code, name)
		require.ErrorIs(t, got, ErrBrokeOff, name)
		assert.Equal(t, errTruncated, lines(t, p, rec)[0].Error, name)

		p, rec = loggedProxy(t, cut, Config{Hooks: h, Unavailable: own, Transport: failingTransport{errors.New("dial")}})
		require.Equal(t, http.StatusServiceUnavailable, do(p, get("/x")).Code, name)
		require.NotErrorIs(t, got, ErrBrokeOff, name)
		assert.Equal(t, errUnavailable, lines(t, p, rec)[0].Error, name)
	}
}
