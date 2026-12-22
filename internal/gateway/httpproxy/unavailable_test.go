package httpproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

// A request that the upstream has may have been carried out: when its client
// leaves, or its session ends, before the answer, its line does not say that the
// upstream was unavailable. The answer of an ended session stays as it was.
func TestEndBeforeAnswer(t *testing.T) {
	for _, proto := range []int{1, 2} {
		for _, who := range []string{"client", "session"} {
			t.Run(fmt.Sprintf("HTTP/%d, the %s", proto, who), func(t *testing.T) {
				client, leave := context.WithCancel(t.Context())
				session, end := context.WithCancel(t.Context())
				defer end()
				ends := map[string]func(){"client": leave, "session": end}[who]
				up := newUpstream(t, func(_ http.ResponseWriter, r *http.Request) {
					ends()
					<-r.Context().Done()
				})
				p, rec := loggedProxy(t, up, Config{})
				served := make(chan struct{})
				front := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(served)
					ctx, cancel := context.WithCancel(r.Context())
					defer context.AfterFunc(session, cancel)() // as the pipeline does
					p.ServeHTTP(w, r.WithContext(ctx))
				}))
				front.EnableHTTP2 = proto == 2
				front.StartTLS()
				defer front.Close()

				req, err := http.NewRequestWithContext(client, http.MethodDelete, front.URL+"/x", nil)
				require.NoError(t, err)
				res, err := front.Client().Do(req)
				if who == "client" {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.NoError(t, err)
					defer res.Body.Close() //nolint:errcheck // test client
					body, err := io.ReadAll(res.Body)
					require.NoError(t, err)
					require.Equal(t, proto, res.ProtoMajor)
					require.Equal(t, http.StatusBadGateway, res.StatusCode)
					require.Equal(t, errUnavailable+"\n", string(body))
				}
				<-served
				es := lines(t, p, rec)
				require.Len(t, es, 1)
				require.Equal(t, [3]any{"allow", http.StatusBadGateway, errTruncated}, [3]any{es[0].Decision, es[0].Status, es[0].Error})
			})
		}
	}
}
