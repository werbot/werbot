package kubeproxy_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
)

func TestPodStreamOf(t *testing.T) {
	for _, verb := range []string{"exec", "attach", "portforward"} {
		got, ok := kubeproxy.PodStreamOf("/api/v1/namespaces/default/pods/web/" + verb)
		require.True(t, ok, verb)
		require.Equal(t, kubeproxy.PodStream{Namespace: "default", Pod: "web", Verb: verb}, got)
	}
	for _, path := range []string{
		"/", "", "/api/v1/namespaces/default/pods/web/proxy", "/api/v1/namespaces/default/pods/web/exec/", "/api/v1/namespaces/default/pods/web/exec/x",
		"/api/v1/namespaces/default/pods/web", "/api/v1/namespaces//pods/web/exec", "/api/v1/namespaces/default/pods//exec", "/api/v1/namespaces/default/services/web/exec",
		"/api/v1/pods/web/exec", "/api/v1/nodes/n1/proxy/exec", "/api/v1/watch/namespaces/default/pods/web/exec", "/apis/apps/v1/namespaces/default/pods/web/exec",
		"/x/api/v1/namespaces/default/pods/web/exec", "/api/v2/namespaces/default/pods/web/exec",
	} {
		_, ok := kubeproxy.PodStreamOf(path)
		require.False(t, ok, path)
	}
}

// Every upgrade is refused with one answer and a line, those the gateway knows
// too, and nothing connects to the cluster.
func TestUnknownUpgradeRejected(t *testing.T) {
	e := newShell(t)
	require.Equal(t, http.StatusOK, e.do(t, http.MethodGet, podsPath, "").StatusCode)
	conns := e.api.Conns()
	paths := []string{podsPath + "/web/exec", podsPath + "/web/attach", podsPath + "/web/portforward", podsPath + "/web/%65xec", podsPath, "/apis/x.example.test/v1/streams", "/version"}
	for _, path := range paths {
		for _, headers := range [][]string{wsHeaders, spdyHeaders} {
			res := e.do(t, http.MethodGet, path+"?command=x&stdout=1", "", headers...)
			requireStatus(t, res, http.StatusBadRequest, "BadRequest", "werbot: upgrade is not supported for this path")
		}
	}
	require.Len(t, e.api.Requests(), 1)
	require.Equal(t, conns, e.api.Conns())
	require.Len(t, e.journal(t), 1+2*len(paths))
}
