package kubeproxy_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

func TestSecretBodiesNeverLogged(t *testing.T) {
	const jsonType, core = "application/json", "/api/v1/namespaces/default/"
	marker := uuid.NewString()
	secret := `{"apiVersion":"v1","kind":"Secret","data":{"plain":"` + marker + `"}}`
	other := `{"apiVersion":"v1","kind":"ConfigMap","data":{"plain":"` + marker + `"}}`
	for name, tc := range map[string]struct {
		method, path, contentType, body string
		logged                          bool
	}{
		"config map":                 {http.MethodPost, core + "configmaps", jsonType, other, true},
		"config map patch":           {http.MethodPatch, core + "configmaps/a", "application/merge-patch+json", other, true},
		"secret":                     {http.MethodPost, core + "secrets", jsonType, secret, false},
		"secret without kind":        {http.MethodPost, core + "secrets", jsonType, `{"data":{"plain":"` + marker + `"}}`, false},
		"secret of any namespace":    {http.MethodPost, "/api/v1/secrets", jsonType, other, false},
		"secret patch":               {http.MethodPatch, core + "secrets/a", "application/json-patch+json", `[{"op":"add","path":"/data/plain","value":"` + marker + `"}]`, false},
		"secret, encoded path":       {http.MethodPatch, core + "%73ecrets/a", "application/merge-patch+json", other, false},
		"secret of a member cluster": {http.MethodPut, "/apis/cluster.example.test/v1/clusters/m/proxy" + core + "secrets/a", jsonType, other, false},
		"secret on another path":     {http.MethodPost, core + "configmaps", jsonType, secret, false},
		"list with a secret":         {http.MethodPost, core + "configmaps", jsonType, `{"kind":"List","items":[` + other + `,` + secret + `]}`, false},
		"list without a secret":      {http.MethodPost, core + "configmaps", jsonType, `{"kind":"List","items":[` + other + `]}`, true},
		"secret in a manifest":       {http.MethodPost, "/apis/example.test/v1/works", jsonType, `{"kind":"Work","spec":{"manifests":[` + secret + `]}}`, false},
		"secret list":                {http.MethodPost, core + "configmaps", jsonType, `{"kind":"SecretList","items":[{"data":{"plain":"` + marker + `"}}]}`, false},
		"kind in another case":       {http.MethodPost, core + "configmaps", jsonType, strings.Replace(secret, "kind", "Kind", 1), false},
		"text":                       {http.MethodPost, core + "configmaps", "text/plain", secret, false},
		"text without a secret":      {http.MethodPost, core + "configmaps", "text/plain", other, false},
		"form":                       {http.MethodPost, core + "configmaps", "application/x-www-form-urlencoded", "plain=" + marker, false},
		"apply":                      {http.MethodPatch, core + "configmaps/a", "application/apply-patch+yaml", "kind: Secret\ndata: {plain: " + marker + "}", false},
		"yaml":                       {http.MethodPost, core + "configmaps", "application/yaml", "kind: Secret\ndata: {plain: " + marker + "}", false},
		"protobuf":                   {http.MethodPost, core + "configmaps", "application/vnd.kubernetes.protobuf", "k8s\x00" + marker, false},
		"cbor":                       {http.MethodPost, core + "configmaps", "application/cbor", "\xd9\xd9\xf7" + marker, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, kubetest.Options{})
			res := e.do(t, tc.method, tc.path, tc.body, "Content-Type: "+tc.contentType)
			require.Equal(t, http.StatusOK, res.StatusCode)
			require.True(t, e.only(t).Body == tc.body, "the API server got another body")
			got := e.journal(t)
			require.Len(t, got, 1)
			require.Equal(t, tc.logged, got[0].Body != "")
			if !tc.logged {
				requireNone(t, e.sink.lines[0], "the querylog", marker)
			}
		})
	}
}

// kubectl keeps the whole object as a text in an annotation, where the names of
// its fields hide nothing.
func TestAppliedConfigurationNotLogged(t *testing.T) {
	const applied, path = "kubectl.kubernetes.io/last-applied-configuration", "/api/v1/namespaces/default/configmaps"
	secret, note := uuid.NewString(), uuid.NewString()
	object, err := json.Marshal(map[string]any{"kind": "ConfigMap", "data": map[string]string{"password": secret}})
	require.NoError(t, err)
	marshal := func(v any) string {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return string(b)
	}
	notes := map[string]string{applied: string(object), "example.test/note": note}
	whole := map[string]any{"kind": "ConfigMap", "metadata": map[string]any{"annotations": notes}, "data": map[string]string{"password": secret}}
	for name, tc := range map[string]struct{ method, contentType, body string }{
		"create":           {http.MethodPost, "application/json", marshal(whole)},
		"another kind":     {http.MethodPost, "application/json", marshal(map[string]any{"kind": "Deployment", "spec": map[string]any{"template": whole}})},
		"list":             {http.MethodPost, "application/json", marshal(map[string]any{"kind": "List", "items": []any{whole}})},
		"merge patch":      {http.MethodPatch, "application/strategic-merge-patch+json", marshal(map[string]any{"metadata": map[string]any{"annotations": notes}})},
		"json patch":       {http.MethodPatch, "application/json-patch+json", marshal([]any{map[string]any{"op": "add", "path": "/metadata/annotations", "value": notes}})},
		"json patch of it": {http.MethodPatch, "application/json-patch+json", marshal([]any{map[string]any{"op": "add", "path": "/metadata/annotations/" + strings.Replace(applied, "/", "~1", 1), "value": string(object)}, map[string]any{"op": "test", "path": "/metadata/name", "value": note}})},
	} {
		e := newEnv(t, kubetest.Options{})
		require.Equal(t, http.StatusOK, e.do(t, tc.method, path, tc.body, "Content-Type: "+tc.contentType).StatusCode, name)
		require.True(t, e.only(t).Body == tc.body, "the API server got another body")
		got := e.journal(t)[0].Body
		requireNone(t, got, "the body of "+name, secret)
		require.Contains(t, got, note, name)
	}
}
