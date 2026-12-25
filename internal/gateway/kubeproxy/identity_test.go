package kubeproxy_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// requireAlice checks that got acts as alice in her session and in no other way.
func requireAlice(t *testing.T, got kubetest.Seen) {
	t.Helper()
	require.Equal(t, "werbot:alice", got.User)
	require.Equal(t, aliceID.String(), got.UID)
	require.Equal(t, []string{"devs", "ops"}, got.Groups)
	require.Equal(t, map[string][]string{"werbot.io/session": {sessionID.String()}}, got.Extra)
	n := 0
	for name, vs := range got.Header {
		if strings.HasPrefix(strings.ReplaceAll(strings.ToLower(name), "_", "-"), "impersonate") {
			n += len(vs)
		}
	}
	require.Equal(t, 5, n, "identity headers besides the gateway's")
}

func TestIdentityHeaders(t *testing.T) {
	for _, http1 := range []bool{false, true} {
		e := newEnv(t, kubetest.Options{HTTP1: http1})
		e.do(t, http.MethodGet, podsPath, "")
		requireAlice(t, e.only(t))
	}
	t.Run("without groups", func(t *testing.T) {
		e := newEnv(t, kubetest.Options{})
		e.cfg.GroupMap = nil
		e.do(t, http.MethodGet, podsPath, "")
		require.Equal(t, "werbot:alice", e.only(t).User)
		require.Empty(t, e.only(t).Groups)
	})
}

// The client cannot add an identity, nor take the gateway's away.
func TestStripClientImpersonation(t *testing.T) {
	for name, headers := range map[string][]string{
		"canonical":     {"Impersonate-User: bob", "Impersonate-Group: admins", "Impersonate-Uid: 1", "Impersonate-Extra-Scopes: all"},
		"lower case":    {"impersonate-user: bob", "impersonate-group: admins"},
		"underscores":   {"Impersonate_User: bob", "IMPERSONATE_GROUP: admins", "impersonate_extra_scopes: all"},
		"the extra key": {"Impersonate-Extra-Werbot.io%2fsession: other"},
		"hop by hop":    {"Connection: Impersonate-User, Impersonate-Group, Impersonate-Uid, Impersonate-Extra-Werbot.io%2fsession"},
	} {
		for i := range 4 {
			e := newEnv(t, kubetest.Options{HTTP1: i%2 == 0})
			if e.http2 = i > 1; e.http2 && name == "hop by hop" {
				continue // HTTP/2 has no such header
			}
			res := e.do(t, http.MethodGet, podsPath, "", headers...)
			require.Equal(t, http.StatusOK, res.StatusCode, name)
			requireAlice(t, e.only(t))
		}
	}
	for _, http2 := range []bool{false, true} {
		e := newEnv(t, kubetest.Options{})
		e.http2 = http2
		e.start(t, nil)
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.front.URL+podsPath, io.MultiReader(strings.NewReader("{}"))) // of unknown length
		require.NoError(t, err)
		r.Trailer = http.Header{"Impersonate-User": {"bob"}, "Digest": {"d"}}
		res, err := e.front.Client().Do(r)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		requireAlice(t, e.only(t))
		require.Contains(t, e.only(t).Trailer, "Digest")
		require.Len(t, e.only(t).Trailer, 1)
	}
}

func TestClientCredentialsStripped(t *testing.T) {
	theirs := newToken()
	e := newEnv(t, kubetest.Options{})
	res := e.do(t, http.MethodGet, podsPath, "",
		"Authorization: Bearer "+theirs, "X-Remote-User: "+theirs, "X-Remote-Group: "+theirs, "X_Remote_Extra_Scopes: "+theirs,
		"Sec-WebSocket-Protocol: base64url.bearer.authorization.k8s.io."+theirs, "X-HTTP-Method-Override: "+theirs, "X-Original-Url: "+theirs,
		"Audit-ID: "+theirs, "X-Kubernetes-Peer-Proxied: "+theirs,
		"Connection: Authorization", "User-Agent: kubectl/v1.37")
	require.Equal(t, http.StatusOK, res.StatusCode)
	seen := e.only(t)
	require.Equal(t, "kubectl/v1.37", seen.Header.Get("User-Agent"))
	require.Len(t, seen.Header["Authorization"], 1)
	for name, vs := range seen.Header {
		requireNone(t, strings.Join(vs, " "), name, theirs)
	}
	// With a certificate as the credential no Authorization replaces the client's.
	e = newEnv(t, kubetest.Options{})
	e.session.Secret = certConfig(e.api.CA.Issue(t, "gateway"))
	e.do(t, http.MethodGet, podsPath, "", "Authorization: Bearer "+theirs)
	require.Empty(t, e.only(t).Header["Authorization"])
}

// A config that never passed Validate gives no system group.
func TestIdentitySystemGroupRejected(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	e.cfg.GroupMap[0].Groups = []string{"system:masters"}
	e.cfg.AllowSystemGroups = true
	e.do(t, http.MethodGet, podsPath, "")
	require.Equal(t, []string{"ops", "system:masters"}, e.only(t).Groups)

	e = newEnv(t, kubetest.Options{})
	e.cfg.GroupMap[0].Groups = []string{"system:masters"}
	res := e.do(t, http.MethodGet, podsPath, "")
	requireStatus(t, res, 403, "Forbidden", "werbot: kubernetes: group system:masters is a system group; enable allow_system_groups")
	require.Zero(t, e.api.Conns())
	got := e.journal(t)
	require.Len(t, got, 1)
	require.Equal(t, "deny", got[0].Decision)
	require.Equal(t, 403, got[0].Status)
	require.Nil(t, got[0].Impersonated)
}

func TestIdentityHeaderValues(t *testing.T) {
	groups := func(g string) *kubernetesv1.Config {
		return &kubernetesv1.Config{GroupMap: []*kubernetesv1.GroupMapping{{TeamId: "*", Groups: []string{g}}}}
	}
	id, err := kubeproxy.NewIdentity(&gateway.Session{User: gateway.User{Login: "a_b-1"}}, groups("équipe à"))
	require.NoError(t, err)
	require.Equal(t, kubeproxy.Identity{User: "werbot:a_b-1", UID: "00000000-0000-0000-0000-000000000000",
		Groups: []string{"équipe à"}, Session: "00000000-0000-0000-0000-000000000000"}, id)

	for _, login := range []string{"", "a b", " a", "a\r\nb", "a\x00", "é"} {
		_, err := kubeproxy.NewIdentity(&gateway.Session{User: gateway.User{Login: login}}, groups("devs"))
		require.Error(t, err, "%q", login)
	}
	for _, group := range []string{"", " system:masters", "a\nb", "a\x7f"} {
		_, err := kubeproxy.NewIdentity(&gateway.Session{User: gateway.User{Login: "alice"}}, groups(group))
		require.Error(t, err, "%q", group)
	}
}

func TestHandlerRefusesAgent(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	c, err := kubeproxy.NewCluster(e.cfg, kubeproxy.Access{Secret: e.session.Secret, Dial: e.session.Dial})
	require.NoError(t, err)
	h, err := kubeproxy.NewHandler(t.Context(), e.session, c, e.cfg)
	require.NoError(t, err)
	require.NoError(t, h.Close())

	e.session.User.Agent = &gateway.Agent{}
	_, err = kubeproxy.NewHandler(t.Context(), e.session, c, e.cfg)
	require.EqualError(t, err, "agents cannot use kubernetes resources yet")
}
