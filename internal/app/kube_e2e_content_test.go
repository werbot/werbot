package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/gateway/mask"
)

// keyFilter stands for the output rule of the Enterprise module: it masks what
// looks like a secret, as the gateway's own mask does, in text and in the
// strings of JSON.
type keyFilter struct{}

func (keyFilter) Cell(_ string, v []byte) []byte      { return mask.Bytes(v, nil, true) }
func (keyFilter) Stream(dst io.Writer) io.WriteCloser { return mask.NewWriter(dst, nil, true) }

func (f keyFilter) JSON(v []byte) ([]byte, error) {
	var doc any
	d := json.NewDecoder(bytes.NewReader(v))
	d.UseNumber()
	if err := d.Decode(&doc); err != nil {
		return nil, err
	}
	return json.Marshal(f.strings(doc))
}

func (f keyFilter) strings(v any) any {
	switch v := v.(type) {
	case string:
		return string(mask.Bytes([]byte(v), nil, true))
	case map[string]any:
		for name := range v {
			v[name] = f.strings(v[name])
		}
	case []any:
		for i := range v {
			v[i] = f.strings(v[i])
		}
	}
	return v
}

// ruleOn gives k an instance of "gw" with a keyFilter, for its front and for
// werbot connect, until the test ends.
func (k *kindStack) ruleOn(t *testing.T) {
	t.Helper()
	front, ssh := k.fronts[0], k.gwSSH
	t.Cleanup(func() { k.fronts[0], k.gwSSH = front, ssh })
	k.gwSSH = k.filterFront(t, keyFilter{})
}

// masking: a value that looks like a key, printed by exec, by logs and in an
// answer of the API, reaches kubectl masked while the rule is on.
func (k *kindStack) masking(t *testing.T) {
	random := make([]byte, 16)
	_, _ = rand.Read(random)
	for i, b := range random {
		random[i] = 'A' + b%26
	}
	key, name := "AKIA"+string(random), "masked-"+uuid.NewString()[:8]
	k.kubectl(t, "-n", kindNamespace, "create", "configmap", name, "--from-literal=key="+key)
	t.Cleanup(func() { k.kubectl(t, "-n", kindNamespace, "delete", "configmap", name) })
	k.inPod(t, "echo "+key+" >/data/"+name+"; echo "+name+" "+key+" >/proc/1/fd/1")
	t.Cleanup(func() { k.inPod(t, "rm /data/"+name) })
	read := func(t *testing.T, kc kubectl) map[string]string {
		return map[string]string{
			"exec":       kc.ok(t, "exec", "web", "--", "cat", "/data/"+name),
			"logs":       kc.ok(t, "logs", "web"),
			"api answer": kc.ok(t, "get", "configmap", name, "-o", "yaml"),
		}
	}
	shows := func(what, out string) bool {
		return assert.True(t, strings.Contains(out, key), "%s: the value is shown", what)
	}

	for what, out := range read(t, k.login(t, "prod")) {
		shows(what+", no rule", out) // positive control
	}
	settings := werbotv1connect.NewSettingsServiceClient(k.web, k.url)
	set := func(mode string) {
		_, err := settings.UpdateSettings(context.Background(), connect.NewRequest(&werbotv1.UpdateSettingsRequest{
			Settings: &werbotv1.OrgSettings{MaskOutput: mode}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"mask_output"}}}))
		require.NoError(t, err)
	}
	set("all")
	require.Eventually(t, func() bool {
		out := k.login(t, "prod").ok(t, "exec", "web", "--", "cat", "/data/"+name)
		return out == "[masked]\n"
	}, settle, 200*time.Millisecond, "mask_output all masks the output of exec")
	for what, out := range read(t, k.login(t, "prod")) { // the setting is about exec sessions (docs/policies.md)
		t.Logf("mask_output=all, %s: value shown = %v", what, strings.Contains(out, key))
	}
	set("agents")

	k.ruleOn(t)
	masked := func(t *testing.T, kc kubectl) {
		for what, out := range read(t, kc) {
			assert.False(t, strings.Contains(out, key), "%s: the value is masked", what)
			assert.Contains(t, out, "[masked]", what)
		}
	}
	for _, websocket := range []bool{true, false} {
		t.Run(protocols[websocket], func(t *testing.T) {
			kc := k.login(t, "prod")
			kc.websocket = websocket
			masked(t, kc)
		})
	}
	t.Run("werbot connect", func(t *testing.T) {
		kc, _ := k.connect(t)
		masked(t, kc)
	})
}

// logTypes are the content types of the logs the kubelet serves, which is what
// the output filter meets: text but for the listing of a directory, which is HTML.
func (k *kindStack) logTypes(t *testing.T) {
	cfg, err := clientcmd.BuildConfigFromFlags("", k.config)
	require.NoError(t, err)
	hc, err := rest.HTTPClientFor(cfg)
	require.NoError(t, err)
	get := func(path string) (string, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, cfg.Host+path, nil)
		require.NoError(t, err)
		res, err := hc.Do(req)
		require.NoError(t, err)
		defer res.Body.Close() //nolint:errcheck // test client
		body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, res.StatusCode, path)
		return res.Header.Get("Content-Type"), string(body)
	}
	node := "/api/v1/nodes/" + k.node + "/proxy/logs/"
	_, list := get(node + "containers/")
	file := regexp.MustCompile(`href="([^"]+\.log)"`).FindStringSubmatch(list)
	require.NotNil(t, file)
	for path, want := range map[string]string{
		"/api/v1/namespaces/e2e/pods/web/log": "text/plain",
		node:                                  "text/html; charset=utf-8",
		node + "containers/" + file[1]:        "text/plain; charset=utf-8",
		node + "alternatives.log":             "text/plain; charset=utf-8",
	} {
		got, _ := get(path)
		t.Logf("%s: Content-Type %q", path, got)
		assert.Equal(t, want, got, path)
	}
}
