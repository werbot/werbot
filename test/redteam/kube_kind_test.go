//go:build redteam

package redteam

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector/kubernetes"
)

// The same rules on a real API server: the kind cluster of deploy/e2e/kind, which
// somebody else starts. WERBOT_TEST_KIND is the file of its internal kubeconfig;
// the tests skip without it. What the cluster got is in its audit log.
const (
	kindAudit = "/var/log/kubernetes/audit.log"
	kindGroup = "e2e-users" // of the fixtures
	kindPods  = "/api/v1/namespaces/e2e/pods"
)

// newKind is the kind cluster as a resource bound to alice. Both gateways join the
// docker network of the cluster until Cleanup.
func newKind(t *testing.T) *kube {
	t.Helper()
	path := os.Getenv("WERBOT_TEST_KIND")
	if path == "" {
		t.Skip("WERBOT_TEST_KIND names no kubeconfig of a kind cluster")
	}
	apps(t)
	file, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)
	require.Len(t, file.Clusters, 1)
	at := slices.Collect(maps.Values(file.Clusters))[0]
	raw, err := os.ReadFile(path) //nolint:gosec // the file the caller names
	require.NoError(t, err)
	for _, gw := range []string{"gw1", "gw2"} {
		joinKind(t, gw)
	}
	server, err := url.Parse(at.Server)
	require.NoError(t, err)
	k := &kube{name: "rt-kube-kind", pods: kindPods, node: server.Hostname()} // kind names the container so
	k.id = addBound(t, st.Edge, &werbotv1.CreateResourceRequest{Name: k.name, Type: kubernetes.TypeName, GatewayId: st.PoolID.String()},
		kubeConfig(at.Server, string(at.CertificateAuthorityData), kindGroup))
	setKubeconfig(t, k.id, raw)
	for _, gw := range []string{"gw1", "gw2"} {
		k.waitServed(t, newBrowser(t, gw))
	}
	return k
}

// joinKind connects the container of the gateway gw to the docker network kind.
func joinKind(t *testing.T, gw string) {
	t.Helper()
	if slices.Contains(st.Container(t, gw).Networks, "kind") {
		return
	}
	id, err := st.Compose(t.Context(), "ps", "-q", gw)
	require.NoError(t, err)
	id = strings.TrimSpace(id)
	docker(t, "network", "connect", "kind", id)
	t.Cleanup(func() { docker(t, "network", "disconnect", "kind", id) })
}

// docker is the output of docker args.
func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(context.WithoutCancel(t.Context()), "docker", args...).Output() //nolint:gosec // fixed binary, arguments of the tests
	require.NoError(t, err, "docker %s", args[0])
	return string(out)
}

// kindEvent is a request in the audit log of the API server.
type kindEvent struct {
	AuditID                  string
	RequestURI               string
	RequestReceivedTimestamp time.Time
	ObjectRef                struct{ Resource, Subresource, Namespace string }
	ImpersonatedUser         struct {
		Username, UID string
		Groups        []string
		Extra         map[string][]string
	}
}

// session is the session the event names, uuid.Nil for none or more than one.
func (e kindEvent) session() uuid.UUID {
	id, err := uuid.Parse(strings.Join(e.ImpersonatedUser.Extra["werbot.io/session"], ","))
	if err != nil {
		return uuid.Nil
	}
	return id
}

// audited are the requests for resource, "pods/exec" for example, since from, each
// once: the log has a line for every stage of one.
func (k *kube) audited(t *testing.T, from time.Time, resource string) (out []kindEvent) {
	t.Helper()
	field, value := `"resource":"`, resource
	if _, sub, ok := strings.Cut(resource, "/"); ok {
		field, value = `"subresource":"`, sub
	}
	known := map[string]bool{}
	for line := range strings.Lines(docker(t, "exec", k.node, "sh", "-c", `grep -F -- "$1" "$2" || [ $? = 1 ]`, "sh", field+value+`"`, kindAudit)) {
		var e kindEvent
		if json.Unmarshal([]byte(line), &e) != nil { // the last line may be half written
			continue
		}
		if e.RequestReceivedTimestamp.Before(from) || known[e.AuditID] || strings.TrimSuffix(e.ObjectRef.Resource+"/"+e.ObjectRef.Subresource, "/") != resource {
			continue
		}
		known[e.AuditID] = true
		out = append(out, e)
	}
	return out
}

// settled waits until the audit log has a request sent now: it is written in order,
// so it has every earlier one too.
func (k *kube) settled(t *testing.T, b browser, token string, from time.Time) {
	t.Helper()
	mark := rand.Text()
	require.Equal(t, http.StatusOK, b.get(t, k.url(kindPods+"?labelSelector=rt%3D"+mark), bearer(nil, token)).code)
	require.True(t, within(kubeWait, func() bool {
		return slices.ContainsFunc(k.audited(t, from, "pods"), func(e kindEvent) bool { return strings.Contains(e.RequestURI, mark) })
	}), "a request does not come up in the audit log")
}

// TestKubeKindImpersonationIgnored (К4 §7): the API server itself takes a client
// that asks for another identity for the one the gateway gives.
func TestKubeKindImpersonationIgnored(t *testing.T) {
	k := newKind(t)
	b, mark := newBrowser(t, "gw1"), rand.Text()
	token, from := k.waitServed(t, b), time.Now().UTC()
	const path = "/apis/authentication.k8s.io/v1/selfsubjectreviews"
	asked := impersonations(mark)
	for how, h := range asked {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, k.url(path), strings.NewReader(`{"kind":"SelfSubjectReview","apiVersion":"authentication.k8s.io/v1"}`))
		require.NoError(t, err)
		req.Header = bearer(h, token)
		req.Header.Set("Content-Type", "application/json")
		r, err := do(b.c, req)
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, r.code, how)
		var review struct {
			Status struct {
				UserInfo struct {
					Username, UID string
					Groups        []string
					Extra         map[string][]string
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(r.body), &review))
		who := review.Status.UserInfo
		assert.Equal(t, "werbot:alice", who.Username, how)
		assert.Equal(t, st.AliceID.String(), who.UID, how)
		assert.ElementsMatch(t, []string{kindGroup, "system:authenticated"}, who.Groups, how)
		assert.Equal(t, []string{"werbot.io/session"}, slices.Collect(maps.Keys(who.Extra)), how)
		assert.False(t, strings.Contains(r.body, mark), how)
	}
	k.settled(t, b, token, from)
	events := k.audited(t, from, "selfsubjectreviews")
	require.Equal(t, len(asked), len(events), "requests in the audit log")
	for _, e := range events {
		assert.Equal(t, "werbot:alice", e.ImpersonatedUser.Username)
		assert.Equal(t, k.id, kubeSession(t, e.session()).resource, "the session in the audit log")
	}
}

// TestKubeKindExecRecorded (К4 §7): the API server gets as many execs as the gateway
// recorded, over both entrances, both protocols and another spelling of the path,
// and none through a proxy subresource or without a child session.
func TestKubeKindExecRecorded(t *testing.T) {
	k := newKind(t)
	b := newBrowser(t, "gw1")
	entrances := []*rest.Config{k.front(t, "gw1"), k.connected(t)}
	token, from, ran := entrances[0].BearerToken, time.Now().UTC(), 0
	for _, cfg := range entrances {
		for _, protocol := range kubeProtocols {
			var out strings.Builder
			require.NoError(t, kubectlExec(cfg, protocol, kindPods+"/web/exec", &out, "echo", kubeGreeting), protocol)
			require.Equal(t, kubeGreeting+"\n", out.String())
			ran++
		}
	}
	const command = "?command=echo&command=hello+from+the+pod&stdout=true"
	require.Equal(t, http.StatusSwitchingProtocols, b.upgrade(t, http.MethodGet, k.url(kindPods+"/web/%65xec"+command), bearer(execUpgrade(), token)))
	ran++
	proxies := map[string]string{"pods/proxy": kindPods + "/web:8080/proxy/", "services/proxy": "/api/v1/namespaces/e2e/services/web:80/proxy/",
		"nodes/proxy": "/api/v1/nodes/" + k.node + "/proxy/metrics"}
	for _, path := range proxies { // positive control: allowed or not, the API server gets it and writes it down
		b.get(t, k.url(path), bearer(nil, token))
	}
	for _, path := range slices.Concat(slices.Collect(maps.Values(proxies)), []string{"/api/v1/nodes/" + k.node + "/proxy/exec/e2e/web/web" + command}) {
		assert.Equal(t, http.StatusBadRequest, b.upgrade(t, http.MethodGet, k.url(path), bearer(execUpgrade(), token)), path)
	}
	customPolicy(t, "rt-kube-no-exec", `forbid (principal, action == Werbot::Action::"kubernetes.connect", resource) when { context.kind == "exec" };`)
	for _, protocol := range kubeProtocols {
		require.ErrorContains(t, kubectlExec(entrances[0], protocol, kindPods+"/web/exec", io.Discard, "echo", "x"), "werbot: exec denied: ", "%s without a child session", protocol)
	}

	k.settled(t, b, token, from)
	var ids []uuid.UUID
	for _, e := range k.audited(t, from, "pods/exec") {
		ids = append(ids, e.session())
	}
	require.Len(t, ids, ran, "the execs the cluster got")
	k.requireRecorded(t, "echo '"+kubeGreeting+"'", ids...)
	for resource := range proxies {
		assert.Equal(t, 1, len(k.audited(t, from, resource)), "%s: the positive control and nothing else", resource)
	}
}
