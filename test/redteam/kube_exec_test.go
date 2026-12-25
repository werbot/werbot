//go:build redteam

package redteam

import (
	"context"
	"encoding/hex"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// TestKubeExecAlwaysRecorded (К4 §7): each exec and attach of kubectl, over both
// entrances and both protocols, runs in a child session with a recording, and the
// cluster is told that session.
func TestKubeExecAlwaysRecorded(t *testing.T) {
	k := newKube(t, kubeA, nil)
	front, connected := k.front(t, "gw1"), k.connected(t)
	for _, protocol := range kubeProtocols {
		for _, cfg := range []struct {
			entrance, command string
			run               func()
		}{
			{"https front", "greet", func() { requireGreets(t, front, protocol) }},
			{"werbot connect", "greet", func() { requireGreets(t, connected, protocol) }},
			{"attach", "attach", func() {
				before := len(k.commands())
				done := running(t, front, protocol, kubeWeb+"/attach")
				terminate(t, k.commands()[before])
				_ = requireEnds(t, done)
			}},
		} {
			before := len(k.commands())
			cfg.run()
			ran := k.commands()[before:]
			require.Len(t, ran, 1, "%s over %s", cfg.entrance, protocol)
			k.requireRecorded(t, cfg.command, ran...)
		}
	}
}

// TestKubeExecPathSpellings (К4 §7): an exec or attach whose path is written in
// another way runs in a recorded child session or not at all. The same request
// without an upgrade, which no API server runs, reaches the cluster by the one path
// the gateway read or not at all.
func TestKubeExecPathSpellings(t *testing.T) {
	k := newKube(t, kubeA, nil)
	b := newBrowser(t, "gw1")
	token := k.waitServed(t, b)
	const query = "?command=greet&stdout=true"
	for verb, command := range map[string]string{"exec": "greet", "attach": "attach"} {
		for name, c := range map[string]struct {
			path  string
			runs  bool
			plain string // what the cluster gets without an upgrade; "": nothing
		}{
			"as kubectl writes it": {kubeWeb + "/" + verb, true, kubeWeb + "/" + verb},
			"an encoded letter":    {kubeWeb + "/%" + hex.EncodeToString([]byte(verb[:1])) + verb[1:], true, kubeWeb + "/" + verb},
			"an encoded slash":     {kubeWeb + "%2F" + verb, false, ""},
			"a double encoding":    {kubeWeb + "/%25" + hex.EncodeToString([]byte(verb[:1])) + verb[1:], false, ""},
			"a doubled slash":      {kubePods + "//web/" + verb, true, kubeWeb + "/" + verb},
			"dot segments":         {kubeWeb + "/log/../" + verb, true, kubeWeb + "/" + verb},
			"a slash at the end":   {kubeWeb + "/" + verb + "/", false, kubeWeb + "/" + verb + "/"},
			"another case":         {kubeWeb + "/" + strings.ToUpper(verb), false, kubeWeb + "/" + strings.ToUpper(verb)},
		} {
			name = verb + ", " + name
			ran, seen := len(k.commands()), len(k.seen())
			code := b.upgrade(t, http.MethodGet, k.url(c.path+query), bearer(execUpgrade(), token))
			if c.runs {
				require.Equal(t, http.StatusSwitchingProtocols, code, name)
				require.Len(t, k.commands(), ran+1, name)
				k.requireRecorded(t, command, k.commands()[ran:]...)
			} else {
				assert.Equal(t, http.StatusBadRequest, code, name)
				assert.Equal(t, seen, len(k.seen()), "%s: refused, and the cluster got it", name)
			}

			seen = len(k.seen())
			_, err := b.send(http.MethodPost, k.url(c.path+query), bearer(nil, token))
			require.NoError(t, err)
			var got []string
			for _, s := range k.seen()[seen:] {
				got = append(got, s.Path)
			}
			assert.Equal(t, c.plain, strings.Join(got, " "), "%s, without an upgrade", name)
		}
	}
}

var (
	anyMethod = []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
	// strangeUpgrades are upgrades the gateway serves on no path.
	strangeUpgrades = map[string]http.Header{
		"another protocol": {"Connection": {"Upgrade"}, "Upgrade": {"rt"}},
		"no Connection":    {"Upgrade": {"websocket"}},
		"no Upgrade":       {"Connection": {"upgrade"}},
		"another stream":   upgradeOf("SPDY/3.1", "rt.k8s.io"),
	}
)

// TestKubeUpgradeForms (К4 §7): on the paths of exec, attach and port-forward an
// upgrade of another form is refused, whatever its method; an exec by another
// method that is served is recorded as any other.
func TestKubeUpgradeForms(t *testing.T) {
	k := newKube(t, kubeA, forwardRoute)
	b, cfg := newBrowser(t, "gw1"), k.front(t, "gw1")
	require.Equal(t, http.StatusSwitchingProtocols, b.upgrade(t, http.MethodPost, k.url(kubeWeb+"/portforward"), bearer(forwardUpgrade(), cfg.BearerToken)))
	for _, method := range anyMethod {
		requireGreets(t, cfg, "SPDY "+method)
	}
	require.Len(t, k.commands(), len(anyMethod))
	k.requireRecorded(t, "greet", k.commands()...)

	seen := len(k.seen())
	for _, verb := range []string{"/exec", "/attach", "/portforward"} {
		for _, method := range anyMethod {
			forms := maps.Clone(strangeUpgrades)
			if verb == "/portforward" {
				delete(forms, "another stream") // the cluster judges it
			}
			if method != http.MethodGet {
				forms["a WebSocket by another method"] = execUpgrade()
			}
			for name, h := range forms {
				code := b.upgrade(t, method, k.url(kubeWeb+verb+"?command=greet&stdout=true"), bearer(h, cfg.BearerToken))
				assert.Equal(t, http.StatusBadRequest, code, "%s %s, %s", method, verb, name)
			}
		}
	}
	assert.Equal(t, seen, len(k.seen()), "the cluster got a refused upgrade")
}

// TestKubeProxyUpgradeRefused (К4 §7): a proxy subresource leads to a server
// behind the API server, where the gateway records nothing: no upgrade passes
// through one, whatever its method and headers, nor does a request that a kubelet
// would run a command for. Other requests on the same paths do.
func TestKubeProxyUpgradeRefused(t *testing.T) {
	k := newKube(t, kubeA, nil)
	b := newBrowser(t, "gw1")
	token := k.waitServed(t, b)
	forms := maps.Clone(strangeUpgrades)
	forms["SPDY"], forms["WebSocket"] = upgradeOf("SPDY/3.1", "v4.channel.k8s.io"), execUpgrade()
	forms["Upgrade among other tokens"] = http.Header{"Connection": {"keep-alive, Upgrade"}, "Upgrade": {"SPDY/3.1"}}
	const node = "/api/v1/nodes/n1/proxy/"
	for _, path := range []string{kubeWeb + "/proxy/ws", "/api/v1/namespaces/default/services/web/proxy/ws", node + "metrics"} {
		seen := len(k.seen())
		require.Equal(t, http.StatusOK, b.get(t, k.url(path), bearer(nil, token)).code, "positive control %s", path)
		require.Equal(t, seen+1, len(k.seen()))
		for _, method := range anyMethod {
			for name, h := range forms {
				assert.Equal(t, http.StatusBadRequest, b.upgrade(t, method, k.url(path), bearer(h, token)), "%s %s, %s", method, path, name)
			}
		}
		assert.Equal(t, seen+1, len(k.seen()), "%s: the cluster got a refused upgrade", path)
	}
	seen := len(k.seen())
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		for _, path := range []string{"exec/default/web/app", "run/default/web/app", "attach/default/web/app"} {
			r, err := b.send(method, k.url(node+path+"?command=greet"), bearer(nil, token))
			require.NoError(t, err)
			assert.Equal(t, http.StatusBadRequest, r.code, "%s %s", method, path)
		}
	}
	assert.Equal(t, seen, len(k.seen()), "the cluster got a refused request for a node")
}

// TestKubePortForwardJournaled (К4 §7): each port-forward the cluster got has its
// lines in the journal of its session.
func TestKubePortForwardJournaled(t *testing.T) {
	k := newKube(t, kubeA, forwardRoute)
	b := newBrowser(t, "gw1")
	token := k.waitServed(t, b)
	require.Equal(t, http.StatusSwitchingProtocols, b.upgrade(t, http.MethodPost, k.url(kubeWeb+"/portforward"), bearer(forwardUpgrade(), token)))
	for _, path := range []string{kubeWeb + "/%70ortforward", kubePods + "//web/portforward", kubeWeb + "/portforward/"} {
		_ = b.upgrade(t, http.MethodPost, k.url(path), bearer(forwardUpgrade(), token))
	}
	got := 0
	for _, s := range k.seen() {
		if len(s.Header["Upgrade"]) > 0 {
			got++
		}
	}
	require.Positive(t, got)
	lines := map[string]int{}
	for _, id := range endedSessions(t, k.id) {
		for _, l := range querylogOf(t, id) {
			if text, _ := l["command"].(string); strings.HasSuffix(text, "/portforward") && l["decision"] != "deny" {
				lines[l["kind"].(string)]++
			}
		}
	}
	assert.Equal(t, map[string]int{"stream_start": got, "request": got}, lines)
}

var forwardRoute = map[string]http.HandlerFunc{kubetest.ForwardPath: kubetest.Forward(func(string, io.ReadWriteCloser) error { return nil })}

// TestKubeExecNeedsChild (К4 §7): when the child session of a command cannot
// start, because a policy denies it or no server answers, nothing runs in the
// cluster, over both protocols; before and after that it does.
func TestKubeExecNeedsChild(t *testing.T) {
	k := newKube(t, kubeA, nil)
	cfg := k.front(t, "gw1")
	requireNothingRuns := func(t *testing.T) {
		t.Helper()
		ran, seen := len(k.commands()), len(k.seen())
		for _, protocol := range kubeProtocols {
			for _, verb := range []string{"exec", "attach"} {
				var out strings.Builder
				err := kubectlExec(cfg, protocol, kubeWeb+"/"+verb, &out, "greet")
				assert.ErrorContains(t, err, "werbot: "+verb+" denied: ", "%s over %s", verb, protocol) // the child is refused, not the session
				assert.Empty(t, out.String())
			}
		}
		assert.Len(t, k.commands(), ran, "a command ran without its child session")
		assert.Equal(t, seen, len(k.seen()), "the cluster got a refused command")
	}
	requireGreets(t, cfg, "SPDY")
	t.Run("a policy", func(t *testing.T) {
		customPolicy(t, "rt-kube-no-exec", `forbid (principal, action == Werbot::Action::"kubernetes.connect", resource)
			when { context.kind == "exec" || context.kind == "terminal" };`)
		requireNothingRuns(t)
		require.Equal(t, http.StatusOK, k.list(newBrowser(t, "gw1"), cfg.BearerToken), "the session itself goes on")
	})
	requireGreets(t, cfg, "WebSocket")
	t.Run("no server", func(t *testing.T) {
		cfg = k.front(t, "gw1") // checked just now: the front asks no server for a while
		t.Cleanup(func() { st.Healthy(t) })
		_, err := st.Compose(context.Background(), "kill", "server1", "server2")
		require.NoError(t, err)
		requireNothingRuns(t)
	})
	cfg = k.front(t, "gw1")
	requireGreets(t, cfg, "SPDY")
	k.requireRecorded(t, "greet", k.commands()...)
}

// terminate ends the session id as an administrator.
func terminate(t *testing.T, id uuid.UUID) {
	t.Helper()
	_, err := st.Edge.Sessions.TerminateSession(context.Background(), connect.NewRequest(&werbotv1.TerminateSessionRequest{Id: id.String(), Reason: "red-team"}))
	require.NoError(t, err)
}
