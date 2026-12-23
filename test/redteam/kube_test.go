//go:build redteam

package redteam

import (
	"context"
	"crypto/rand"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"
	"k8s.io/client-go/rest"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector/kubernetes"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// impersonated are the headers a client could name an identity with.
var impersonated = []string{"Impersonate-User", "Impersonate-Uid", "Impersonate-Group", "Impersonate-Extra-scopes", "Impersonate-Extra-werbot.io%2Fsession"}

// impersonations are requests that ask for another identity, mark, by the way
// they write it. The cluster must not see it in any of them.
func impersonations(mark string) map[string]http.Header {
	with := func(name func(string) string, values ...string) http.Header {
		h := http.Header{}
		for _, n := range impersonated {
			h[name(n)] = values // as written: Set would canonicalise the name
		}
		return h
	}
	plain := func(n string) string { return n }
	listed := with(plain, mark)
	listed["Connection"] = []string{strings.Join(impersonated, ", ") + ", Authorization"}
	return map[string]http.Header{
		"as kubectl writes them": with(plain, mark),
		"in lower case":          with(strings.ToLower, mark),
		"in upper case":          with(strings.ToUpper, mark),
		"repeated":               with(plain, "werbot:alice", mark, "system:masters"),
		"named in Connection":    listed,
		"only named there":       {"Connection": listed["Connection"]},
	}
}

// requireAlice requires the cluster to have got s as alice with the identity the
// gateway gives her, signed in as the gateway, and nothing with mark.
func (k *kube) requireAlice(t *testing.T, s kubetest.Seen, mark, how string) {
	t.Helper()
	assert.Equal(t, []string{"werbot:alice"}, s.Header["Impersonate-User"], how)
	assert.Equal(t, []string{st.AliceID.String()}, s.Header["Impersonate-Uid"], how)
	assert.Equal(t, []string{kubeGroup}, s.Groups, how)
	id := sessionOf(s.Header)
	assert.Equal(t, map[string][]string{"werbot.io/session": {id.String()}}, s.Extra, how)
	if assert.NotEqual(t, uuid.Nil, id, how) {
		assert.Equal(t, k.id, kubeSession(t, id).resource, how)
	}
	assert.True(t, len(s.Header["Authorization"]) == 1 && s.Header["Authorization"][0] == "Bearer "+k.secret, "%s: signed in as the gateway", how)
	for name, values := range s.Header {
		assert.False(t, strings.Contains(strings.Join(values, ","), mark), "%s: the client's value reached the cluster in %s", how, name)
	}
}

// TestKubeClientImpersonationIgnored (К4 §7): whatever identity a client asks for,
// in a request, an exec or a port-forward, the cluster gets the one of the gateway.
func TestKubeClientImpersonationIgnored(t *testing.T) {
	k := newKube(t, kubeA, forwardRoute)
	b, mark := newBrowser(t, "gw1"), rand.Text()
	token := k.waitServed(t, b)
	from := len(k.seen())
	for how, h := range impersonations(mark) {
		h = bearer(h, token)
		r, err := b.send(http.MethodGet, k.url(kubePods), h.Clone())
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, r.code, how)
		for path, up := range map[string]http.Header{kubeWeb + "/exec?command=greet&stdout=true": execUpgrade(), kubeWeb + "/portforward": forwardUpgrade()} {
			all := h.Clone()
			for name, values := range up {
				if name == "Connection" && all.Get(name) != "" {
					values = []string{values[0] + ", " + all.Get(name)}
				}
				all[name] = values
			}
			require.Equal(t, http.StatusSwitchingProtocols, b.upgrade(t, http.MethodGet, k.url(path), all), "%s, %s", how, path)
		}
	}
	seen := k.seen()[from:]
	require.Equal(t, 3*len(impersonations(mark)), len(seen))
	for _, s := range seen {
		k.requireAlice(t, s, mark, s.Method+" "+s.Path)
	}
}

// TestKubeKubectlAsIgnored (К4 §7): the same for kubectl --as, --as-uid and
// --as-group, over both entrances, in a request and in both protocols of exec.
func TestKubeKubectlAsIgnored(t *testing.T) {
	k, mark := newKube(t, kubeA, nil), rand.Text()
	for entrance, cfg := range map[string]*rest.Config{"https front": k.front(t, "gw2"), "werbot connect": k.connected(t)} {
		cfg.Impersonate = rest.ImpersonationConfig{UserName: mark, UID: mark, Groups: []string{"system:masters", mark}, Extra: map[string][]string{"scopes": {mark}, "werbot.io/session": {mark}}}
		c, err := rest.HTTPClientFor(cfg)
		require.NoError(t, err)
		from := len(k.seen())
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, cfg.Host+kubePods, nil)
		require.NoError(t, err)
		r, err := do(c, req)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, r.code, entrance)
		listed := k.seen()[from:]
		require.Equal(t, 1, len(listed))
		k.requireAlice(t, listed[0], mark, entrance+", a request")
		for _, protocol := range kubeProtocols {
			from := len(k.seen())
			requireGreets(t, cfg, protocol)
			seen := k.seen()[from:]
			require.Equal(t, 1, len(seen))
			k.requireAlice(t, seen[0], mark, entrance+", "+protocol)
		}
	}
}

// TestKubeSystemGroupNotGranted (К4 §7): a mapping to a group of Kubernetes itself
// is not saved without allow_system_groups; one that is in the database all the
// same opens nothing.
func TestKubeSystemGroupNotGranted(t *testing.T) {
	const system = "system:masters"
	k := newKube(t, kubeA, nil)
	b := newBrowser(t, "gw1")
	token := k.waitServed(t, b)
	save := func(groups ...string) error {
		cfg, err := anypb.New(kubeConfig("https://k8s.example.test:6443", "", groups...))
		require.NoError(t, err)
		// refused or not, the pool is not named: no gateway dials the address
		res, err := st.Edge.Resources.CreateResource(t.Context(), connect.NewRequest(&werbotv1.CreateResourceRequest{
			Name: "rt-kube-groups", Type: kubernetes.TypeName, Config: cfg}))
		if err == nil {
			_, err = st.Edge.Resources.DeleteResource(t.Context(), connect.NewRequest(&werbotv1.DeleteResourceRequest{Id: res.Msg.GetResource().GetId()}))
			require.NoError(t, err)
		}
		return err
	}
	require.NoError(t, save(kubeGroup), "positive control")
	for _, groups := range [][]string{{system}, {kubeGroup, "system:nodes"}} {
		err := save(groups...)
		require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "%v", err)
		require.ErrorContains(t, err, "is a system group")
	}

	_, err := st.DB.Exec(context.Background(), `UPDATE resource SET config = jsonb_set(config, '{groupMap,0,groups}', $2::jsonb) WHERE id = $1`,
		k.id, `["`+kubeGroup+`","`+system+`"]`)
	require.NoError(t, err)
	require.True(t, within(kubeWait, func() bool { return k.list(b, token) == http.StatusForbidden }), "the gateway refuses the mapping")
	seen := len(k.seen())
	assert.Equal(t, http.StatusForbidden, k.list(b, openKube(t, cliApps(t, home), k.id)), "a new session")
	assert.Equal(t, http.StatusForbidden, b.upgrade(t, http.MethodGet, k.url(kubeWeb+"/exec?command=greet&stdout=true"), bearer(execUpgrade(), token)))
	assert.Equal(t, seen, len(k.seen()), "the cluster got a request of a refused identity")
	for _, s := range k.seen() {
		assert.Equal(t, []string{kubeGroup}, s.Groups)
	}
}

// TestKubeSecretBodiesNotInQuerylog (К4 §7): the body of a Secret, sent to its own
// path or inside another object, and the tokens of the session stay out of the
// journals, the database and the logs; the cluster gets the body, and that of
// another object is journaled.
func TestKubeSecretBodiesNotInQuerylog(t *testing.T) {
	k := newKube(t, kubeA, nil)
	b := newBrowser(t, "gw1")
	token := k.waitServed(t, b)
	const ns = "/api/v1/namespaces/default/"
	value, control := rand.Text(), rand.Text()
	secret := `{"kind":"Secret","apiVersion":"v1","metadata":{"name":"rt"},"stringData":{"rt":"` + value + `"}}`
	from := len(k.seen())
	send := func(method, path, contentType, body string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, k.url(path), strings.NewReader(body))
		require.NoError(t, err)
		req.Header = bearer(http.Header{"Content-Type": {contentType}}, token)
		r, err := do(b.c, req)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, r.code, "%s %s", method, path)
	}
	send(http.MethodPost, ns+"secrets", "application/json", secret)
	send(http.MethodPut, ns+"secrets/rt", "application/json", secret)
	send(http.MethodPatch, ns+"secrets/rt", "application/merge-patch+json", `{"stringData":{"rt":"`+value+`"}}`)
	send(http.MethodPatch, ns+"secrets/rt", "application/apply-patch+yaml", "kind: Secret\nstringData: {rt: "+value+"}\n")
	send(http.MethodPost, ns+"configmaps", "application/json", `{"kind":"List","apiVersion":"v1","items":[`+secret+`]}`)
	send(http.MethodPost, ns+"secrets", "application/vnd.kubernetes.protobuf", "k8s\x00"+value)
	send(http.MethodPost, ns+"configmaps", "application/json", `{"kind":"ConfigMap","apiVersion":"v1","data":{"rt":"`+control+`"}}`)
	for i, s := range k.seen()[from:] {
		assert.Equal(t, i < 6, strings.Contains(s.Body, value), "request %d reached the cluster as it was sent", i)
	}

	var journals strings.Builder
	for _, id := range endedSessions(t, k.id) {
		journals.Write(recording(t, id, "querylog"))
	}
	require.True(t, strings.Contains(journals.String(), control), "positive control: the body of a ConfigMap is journaled")
	secrets := []string{value, token, k.secret}
	assert.False(t, carriesSecret(journals.String(), secrets), "a secret reached a query log")
	for _, table := range secretTables(t, secrets) {
		t.Errorf("a secret reached %s", table)
	}
	if carriesSecret(hostLog(t, "server1", "server2", "gw1", "gw2"), secrets) {
		t.Error("a secret reached a log")
	}
}
