package kubeproxy_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// A Kubernetes client reads the own answers of the gateway as API errors.
func TestStatusReadByClient(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	e.api.Close()
	for target, is := range map[string]func(error) bool{podsPath: apierrors.IsServiceUnavailable, "/api/%2f": apierrors.IsBadRequest} {
		res := e.do(t, http.MethodGet, target, "")
		var st metav1.Status
		require.NoError(t, json.Unmarshal([]byte(res.Body), &st))
		require.Equal(t, metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, st.TypeMeta)
		require.True(t, is(apierrors.FromObject(&st)), target)
	}
}
