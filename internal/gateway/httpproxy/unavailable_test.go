package httpproxy

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// failingTransport reaches no upstream.
type failingTransport struct{ err error }

func (t failingTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, t.err }

// Config.Unavailable answers a failed transport and nothing else: not an answer
// of the upstream, nor one that is refused.
func TestUnavailable(t *testing.T) {
	failure := errors.New("dial 10.0.0.1:443")
	var got []error
	own := func(w http.ResponseWriter, err error) {
		got = append(got, err)
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	up := newUpstream(t, nil)
	require.Equal(t, http.StatusOK, do(proxyTo(t, up, Config{Unavailable: own}), get("/")).Code)
	require.Empty(t, got)

	require.Equal(t, http.StatusServiceUnavailable, do(proxyTo(t, up, Config{Transport: failingTransport{failure}, Unavailable: own}), get("/")).Code)
	require.Equal(t, []error{failure}, got)

	archive := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write([]byte("PK\x03\x04"))
	})
	w := do(proxyTo(t, archive, Config{Unavailable: own, Hooks: gateway.SessionHooks{Filter: gateway.NewFilter(&panFilter{})}}), get("/"))
	require.Equal(t, http.StatusBadGateway, w.Code)
	require.Len(t, got, 1)

	w = do(proxyTo(t, up, Config{Transport: failingTransport{failure}}), get("/"))
	require.Equal(t, http.StatusBadGateway, w.Code)
	require.Equal(t, errUnavailable+"\n", w.Body.String())
}
