package kubeproxy_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// The API server may have carried out a request whose client left before the
// answer: its line does not say that the cluster was unavailable, as that of a
// cluster that does not answer does.
func TestClientLeavesBeforeAnswer(t *testing.T) {
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{
		"DELETE " + podsPath + "/web": func(_ http.ResponseWriter, r *http.Request) {
			leave()
			<-r.Context().Done()
		},
	}})
	e.http2 = true
	e.start(t, nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, e.front.URL+podsPath+"/web", nil)
	require.NoError(t, err)
	_, err = e.front.Client().Do(req) //nolint:bodyclose // no answer
	require.ErrorIs(t, err, context.Canceled)
	require.Eventually(t, func() bool { return len(e.sink.kept()) == 1 }, 5*time.Second, time.Millisecond)
	require.Equal(t, http.MethodDelete, e.only(t).Method, "the API server got it")

	e.api.Close()
	require.Equal(t, http.StatusServiceUnavailable, e.do(t, http.MethodDelete, podsPath+"/web", "").StatusCode)
	got := e.journal(t)
	require.Len(t, got, 2)
	for i, want := range []string{"truncated", "werbot: upstream unavailable"} {
		require.Equal(t, [3]any{"allow", http.StatusServiceUnavailable, want}, [3]any{got[i].Decision, got[i].Status, got[i].Error})
	}
}
