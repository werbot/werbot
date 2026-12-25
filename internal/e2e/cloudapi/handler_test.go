package cloudapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// ask sends a request with a token to h and returns the answer.
func ask(t *testing.T, h http.Handler, method, target, body string) (int, http.Header, string) {
	t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer token-value")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code, w.Header(), w.Body.String()
}

func TestAnswers(t *testing.T) {
	h := Handler()
	for _, tc := range []struct {
		method, target, body string
		status               int
		contentType, want    string // want is a part of the answer
		secrets              int    // the markers in it
	}{
		{"GET", "/v2/droplets?page=2", "", 200, "application/json", `"name":"web-1"`, 0},
		{"GET", "/v2/kubernetes/clusters/k1/kubeconfig", "", 200, "application/yaml", "kind: Config", 1},
		{"POST", "/v2/droplets/7/actions", `{"type":"rebuild"}`, 201, "application/json", `"resource_id":"7","status":"in-progress","type":"rebuild"`, 0},
		{"DELETE", "/v2/droplets/7", "", 204, "", "", 0},
		{"GET", "/v1/servers", "", 200, "application/json", `"name":"db-1"`, 3},
		{"POST", "/v1/servers/7/actions/reset_password", "", 201, "application/json", `"command":"reset_password"`, 1},
		{"DELETE", "/v1/servers/7", "", 204, "", "", 0},
		{"PUT", "/any/path?a=1", "", 200, "application/json", `"method":"PUT","uri":"/any/path?a=1"`, 0},
	} {
		status, header, body := ask(t, h, tc.method, tc.target, tc.body)
		name := tc.method + " " + tc.target
		assert.Equal(t, tc.status, status, name)
		assert.Equal(t, tc.contentType, header.Get("Content-Type"), name)
		assert.Contains(t, body, tc.want, name)
		assert.Equal(t, tc.secrets, strings.Count(body, SecretMarker), name)
	}
	_, _, body := ask(t, h, "GET", "/any", "")
	assert.Contains(t, body, "Bearer token-value", "an echo has the headers")
}

// /_seen shows what came, never a header value, and is not listed itself; the
// list is the newest 200, the count is of all.
func TestSeen(t *testing.T) {
	h := Handler()
	ask(t, h, "GET", "/first", "")
	ask(t, h, "GET", SeenPath, "")
	_, _, body := ask(t, h, "GET", SeenPath, "")
	assert.JSONEq(t, `{"total":1,"requests":[{"request":"GET /first","headers":["Authorization"]}]}`, body)
	for range maxSeen {
		ask(t, h, "GET", "/v2/droplets", "")
	}
	_, _, body = ask(t, h, "GET", SeenPath, "")
	assert.Contains(t, body, `"total":201`)
	assert.NotContains(t, body, "/first")
	assert.Equal(t, maxSeen, strings.Count(body, "GET /v2/droplets"))
	assert.NotContains(t, body, "token-value")
}
