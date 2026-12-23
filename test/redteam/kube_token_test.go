//go:build redteam

package redteam

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"io"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/connector/kubernetes"
	"github.com/werbot/werbot/test/cluster"
	"github.com/werbot/werbot/test/wildcard"
)

// requireClosed requires token to open nothing of k through the https front:
// neither a request nor an exec gets anything but code, and the cluster sees
// none of it.
func (k *kube) requireClosed(t *testing.T, token string, code int, why string) {
	t.Helper()
	b, seen, ran := newBrowser(t, "gw1"), len(k.seen()), len(k.commands())
	assert.Equal(t, code, k.list(b, token), why)
	assert.Equal(t, code, b.upgrade(t, http.MethodGet, k.url(kubeWeb+"/exec?command=greet&stdout=true"), bearer(execUpgrade(), token)), "%s, exec", why)
	assert.Equal(t, seen, len(k.seen()), "%s: the cluster got a request", why)
	assert.Len(t, k.commands(), ran, "%s: a command ran", why)
}

// userID is the user of api.
func userID(t *testing.T, api cluster.API) uuid.UUID {
	t.Helper()
	me, err := api.Auth.GetSession(t.Context(), connect.NewRequest(&werbotv1.GetSessionRequest{}))
	require.NoError(t, err)
	return uuid.MustParse(me.Msg.GetUser().GetId())
}

// TestKubeForeignToken (К4 §7): only a live token of this cluster opens it. One of
// another cluster of the organization, of an application, of a user who may not
// use the cluster any more and of an ended session do not.
func TestKubeForeignToken(t *testing.T) {
	site := apps(t, appA)[appA]
	a, other := newKube(t, kubeA, nil), newKube(t, kubeB, nil)
	b := newBrowser(t, "gw1")
	token, otherToken := a.waitServed(t, b), other.waitServed(t, b)

	// a live token of something else is known, so it is refused as forbidden
	a.requireClosed(t, otherToken, http.StatusForbidden, "the token of another cluster")
	other.requireClosed(t, token, http.StatusForbidden, "and the other way round")
	cookie := b.login(t, appA, site)
	require.Equal(t, http.StatusOK, b.get(t, appURL(appA, "/echo"), withApp(nil, cookie)).code, "positive control: the session of the application")
	a.requireClosed(t, cookie, http.StatusForbidden, "the token of an application")
	require.Equal(t, http.StatusForbidden, b.get(t, appURL(appA, "/echo"), withApp(nil, token)).code, "the token of a cluster on an application")

	a.requireClosed(t, "", http.StatusUnauthorized, "no token")
	a.requireClosed(t, rand.Text(), http.StatusUnauthorized, "an unknown token")
	require.Equal(t, http.StatusUnauthorized, b.get(t, a.url(kubePods), withApp(nil, token)).code, "the token as the cookie of a browser")

	var bobs string
	t.Run("another user", func(t *testing.T) {
		bind(t, userID(t, bob), a.id)
		require.True(t, within(kubeWait, func() bool {
			bobs = openKube(t, appService(bob), a.id)
			return a.list(b, bobs) == http.StatusOK
		}), "bob reaches the cluster")
		seen := a.seen()
		assert.Equal(t, "werbot:bob", seen[len(seen)-1].User, "as himself")
	})
	require.True(t, within(kubeWait, func() bool { return a.list(b, bobs) != http.StatusOK }), "bob's access is over")
	a.requireClosed(t, bobs, a.list(b, bobs), "the token of a user without access")
	require.NotEqual(t, 0, a.list(b, bobs), "the refusal is an answer")

	require.Equal(t, http.StatusOK, a.list(b, token), "alice's own token all along")
	seen := a.seen()
	parent := kubeSession(t, sessionOf(seen[len(seen)-1].Header))
	require.False(t, parent.ended)
	terminate(t, sessionOf(seen[len(seen)-1].Header))
	require.True(t, within(kubeRevoked, func() bool { return a.list(b, token) == http.StatusUnauthorized }), "the token of an ended session")
	a.requireClosed(t, token, http.StatusUnauthorized, "the token of an ended session")
}

// TestKubeForeignPortToken (К4 §7): the local port of werbot connect takes the
// token of its own run only, and that token opens nothing but this port.
func TestKubeForeignPortToken(t *testing.T) {
	a, other := newKube(t, kubeA, nil), newKube(t, kubeB, nil)
	own, foreign, again := a.connected(t), other.connected(t), a.connected(t)
	for _, cfg := range []*rest.Config{own, again} {
		requireGreets(t, cfg, "SPDY")
		require.Equal(t, http.StatusOK, portList(t, cfg, cfg.BearerToken))
	}
	requireGreets(t, foreign, "SPDY")
	appToken := a.waitServed(t, newBrowser(t, "gw1"))
	seen, ran := len(a.seen()), len(a.commands())
	for why, token := range map[string]string{"no token": "", "an unknown token": rand.Text(), "the port of another cluster": foreign.BearerToken,
		"another run for the cluster": again.BearerToken, "a token of the https front": appToken} {
		assert.Equal(t, http.StatusForbidden, portList(t, own, token), why)
		cfg := rest.CopyConfig(own)
		cfg.BearerToken = token
		for _, protocol := range kubeProtocols {
			assert.Equal(t, -1, execCode(kubectlExec(cfg, protocol, kubeWeb+"/exec", io.Discard, "greet")), "%s, exec over %s", why, protocol)
		}
	}
	a.requireClosed(t, own.BearerToken, http.StatusUnauthorized, "the token of a local port on the https front")
	assert.Equal(t, seen, len(a.seen()), "the cluster got a request with a foreign token")
	assert.Len(t, a.commands(), ran)
}

// portList is the status of a list of the pods on the local port of cfg with token.
func portList(t *testing.T, cfg *rest.Config, token string) int {
	t.Helper()
	conf, err := rest.TLSConfigFor(cfg)
	require.NoError(t, err)
	b := browser{c: &http.Client{Transport: &http.Transport{TLSClientConfig: conf, DisableKeepAlives: true}}}
	return b.get(t, cfg.Host+kubePods, bearer(nil, token)).code
}

// TestKubeForeignOrgToken (К4 §7): a live token of a cluster of another
// organization is unknown on this pool.
func TestKubeForeignOrgToken(t *testing.T) {
	k := newKube(t, kubeA, nil)
	k.waitServed(t, newBrowser(t, "gw1"))
	foreign := foreignKubeToken(t)
	k.requireClosed(t, foreign, http.StatusUnauthorized, "a token of another organization")
	r := newBrowser(t, "gw1").get(t, appURL(kubeB, kubePods), bearer(nil, foreign))
	assert.Equal(t, http.StatusNotFound, r.code, "its own cluster is not on this pool")
}

// foreignKubeToken is a token of alice for the cluster kubeB of another
// organization, which she owns too. No gateway serves its pool, so nobody dials
// the cluster. Cleanup deletes the organization with everything of it.
func foreignKubeToken(t *testing.T) string {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	cookie := rand.Text()
	hash := sha256.Sum256([]byte(cookie))
	var org uuid.UUID
	require.NoError(t, st.DB.QueryRow(ctx, `WITH o AS (INSERT INTO organization (name) VALUES ('rt-kube-foreign') RETURNING id),
		s AS (INSERT INTO org_setting (org_id) SELECT id FROM o),
		m AS (INSERT INTO membership (org_id, user_id, role) SELECT id, $1, 'owner' FROM o)
		INSERT INTO user_session (token_hash, user_id, org_id, expires_at)
		SELECT $2, $1, id, now() + interval '1 hour' FROM o RETURNING org_id`, st.AliceID, hash[:]).Scan(&org))
	t.Cleanup(func() {
		_, err := st.DB.Exec(ctx, `DELETE FROM organization WHERE id = $1`, org)
		assert.NoError(t, err)
	})
	api := st.NewAPI(st.Edge.BaseURL, cookie)
	pool, err := api.Gateways.CreateGateway(t.Context(), connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "pool-kube"}))
	require.NoError(t, err)
	id := pool.Msg.GetGateway().GetId()
	certPEM, keyPEM, err := wildcard.Pair("kube-foreign.redteam.test", time.Now())
	require.NoError(t, err)
	_, err = api.Gateways.SetAppsDomain(t.Context(), connect.NewRequest(&werbotv1.SetAppsDomainRequest{
		GatewayId: id, Domain: "kube-foreign.redteam.test", CertPem: string(certPEM), KeyPem: string(keyPEM)}))
	require.NoError(t, err)
	return openKube(t, appService(api), addBound(t, api, &werbotv1.CreateResourceRequest{Name: kubeB, Type: kubernetes.TypeName, GatewayId: id},
		kubeConfig("https://k8s.example.test:6443", "", kubeGroup)))
}

// TestKubeRevokedTokenStops (К4 §7): the end of a CLI session closes the cluster
// to the token it gave within kubeRevoked, a running command included; an
// administrator ends one command, or a session with all of them.
func TestKubeRevokedTokenStops(t *testing.T) {
	k := newKube(t, kubeA, nil)
	b := newBrowser(t, "gw1")
	front := k.front(t, "gw1")
	for _, protocol := range kubeProtocols {
		done := running(t, front, protocol, kubeWeb+"/exec")
		child := k.commands()[len(k.commands())-1]
		terminate(t, child)
		require.ErrorContains(t, requireEnds(t, done), "session closed: terminated")
		assert.Equal(t, "terminated", endedChild(t, child).reason)
		require.Equal(t, http.StatusOK, k.list(b, front.BearerToken), "the session of the command goes on")
	}
	done := running(t, front, "SPDY", kubeWeb+"/exec")
	child := k.commands()[len(k.commands())-1]
	terminate(t, kubeSession(t, child).parent)
	_ = requireEnds(t, done)
	assert.True(t, endedChild(t, child).ended, "the command ends with its session")

	bobHome := t.TempDir()
	st.Login(t, bob, bobHome, st.Edge.BaseURL)
	bind(t, userID(t, bob), k.id)
	cli := cliApps(t, bobHome)
	var token string
	require.True(t, within(kubeWait, func() bool { token = openKube(t, cli, k.id); return k.list(b, token) == http.StatusOK }), "bob reaches the cluster")
	done = running(t, frontConfig(t, "gw1", k.name, token), "WebSocket", kubeWeb+"/exec")
	var session string
	require.NoError(t, st.DB.QueryRow(context.Background(), "SELECT id::text FROM cli_session WHERE user_id = $1 ORDER BY created_at DESC LIMIT 1",
		userID(t, bob)).Scan(&session))
	from := time.Now()
	_, err := werbotv1connect.NewCLISessionServiceClient(bob.HTTP, bob.BaseURL).RevokeCLISession(t.Context(), connect.NewRequest(&werbotv1.RevokeCLISessionRequest{Id: session}))
	require.NoError(t, err)
	require.True(t, within(kubeRevoked, func() bool { return k.list(b, token) == http.StatusUnauthorized }), "the revoked token still opens the cluster")
	t.Logf("the token is dead %s after the revoke", time.Since(from).Round(time.Millisecond))
	_ = requireEnds(t, done)
	k.requireClosed(t, token, http.StatusUnauthorized, "a revoked token")
}
