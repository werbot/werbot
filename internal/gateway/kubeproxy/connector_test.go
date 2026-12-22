package kubeproxy_test

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

const (
	noPodIdentity = "gateway cannot use its own cluster identity (docs/kubernetes.md#modes)"
	noAgents      = "agents cannot use kubernetes resources yet"
)

// resource is a kubernetes resource with cfg.
func resource(t testing.TB, cfg *kubernetesv1.Config) gateway.Resource {
	t.Helper()
	raw, err := protojson.Marshal(cfg)
	require.NoError(t, err)
	return gateway.Resource{ID: uuid.New(), Name: "prod", Type: "kubernetes", Config: raw}
}

// entrances are the two ways into a session: the handler of the https front and
// the stream of werbot connect. Each sends a request and gives its answer.
var entrances = map[gateway.Kind]func(e *env, t *testing.T, target string) answer{
	gateway.KindHTTP:   (*env).overHandler,
	gateway.KindStream: (*env).overStream,
}

func (e *env) overHandler(t *testing.T, target string) answer {
	t.Helper()
	h, err := kubeproxy.New().Handler(gateway.WithHooks(t.Context(), e.hooks), e.session)
	require.NoError(t, err)
	if c, ok := h.(io.Closer); ok {
		defer c.Close() //nolint:errcheck // nothing to write
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
	return read(t, w.Result())
}

func (e *env) overStream(t *testing.T, target string) answer {
	t.Helper()
	client, served := e.stream(t)
	_, err := io.WriteString(client, "GET "+target+" HTTP/1.1\r\nHost: prod\r\n\r\n")
	require.NoError(t, err)
	res, err := http.ReadResponse(bufio.NewReader(client), nil)
	require.NoError(t, err)
	got := read(t, res)
	require.NoError(t, client.Close())
	require.NoError(t, wait(t, served, 5*time.Second))
	return got
}

// stream serves the session on a stream; served gives the result of Serve.
func (e *env) stream(t *testing.T) (client net.Conn, served <-chan error) {
	t.Helper()
	client, conn := net.Pipe()
	require.NoError(t, client.SetDeadline(time.Now().Add(30*time.Second)))
	e.session.Kind, e.session.Stream = gateway.KindStream, conn
	done := make(chan error, 1)
	ctx := gateway.WithHooks(t.Context(), e.hooks)
	go func() { done <- kubeproxy.New().Serve(ctx, e.session) }()
	t.Cleanup(func() { _ = client.Close() })
	return client, done
}

func wait(t *testing.T, done <-chan error, d time.Duration) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatal("Serve did not return")
		return nil
	}
}

func TestConnectorTraits(t *testing.T) {
	var c gateway.Connector = kubeproxy.New()
	typ, ok := connector.Lookup(c.Type())
	require.True(t, ok)
	require.Equal(t, "kubernetes", c.Type())
	require.Equal(t, typ.Kinds, c.Kinds(), "the kinds of the server type")
	got, ok := gateway.LookupConnector("kubernetes")
	require.True(t, ok, "registered at import")
	require.IsType(t, c, got)
	_, dials := c.(gateway.TargetDialer)
	require.True(t, dials, "the address of the cluster is checked before the session starts")
	b, ok := c.(httpsfront.BearerAppToken)
	require.True(t, ok)
	require.True(t, b.AcceptsBearerAppToken())
}

// Both entrances serve the cluster of the resource as the user of the session.
func TestConnectorServes(t *testing.T) {
	for kind, get := range entrances {
		t.Run(string(kind), func(t *testing.T) {
			e := newEnv(t, kubetest.Options{})
			e.session.Resource = resource(t, e.cfg)
			res := get(e, t, podsPath)
			require.Equal(t, http.StatusOK, res.StatusCode)
			require.Len(t, res.Body, kubetest.ListSize)
			seen := e.only(t)
			require.Equal(t, "werbot:alice", seen.User)
			require.Equal(t, []string{"devs", "ops"}, seen.Groups)
			require.Len(t, e.sink.kept(), 1, "the journal is written")
			require.Equal(t, e.api.Conns(), e.dials.n, "through Session.Dial only")
			require.Eventually(t, func() bool { return e.api.Open() == 0 }, 5*time.Second, time.Millisecond, "the connections are closed")
		})
	}
}

// An agent is refused on both entrances after the person was served; no
// connection to the cluster is made.
func TestAgentRefusedOnBothEntrances(t *testing.T) {
	for kind, get := range entrances {
		t.Run(string(kind), func(t *testing.T) {
			e := newEnv(t, kubetest.Options{})
			e.session.Resource = resource(t, e.cfg)
			require.Equal(t, http.StatusOK, get(e, t, podsPath).StatusCode, "positive control: the person")
			before := e.api.Conns()
			e.session.User.Agent = &gateway.Agent{ID: uuid.New(), RunID: uuid.New()}
			requireStatus(t, get(e, t, podsPath), http.StatusForbidden, "Forbidden", "werbot: "+noAgents)
			require.Equal(t, before, e.api.Conns())
		})
	}
}

// Mode in_cluster needs a gateway with a pod of its own: without one the client
// reads why, and the token of the pod is not used.
func TestInClusterSession(t *testing.T) {
	for kind, get := range entrances {
		t.Run(string(kind), func(t *testing.T) {
			e, _, token := inCluster(t)
			e.session.Resource, e.session.PodIdentity = resource(t, e.cfg), true
			require.Equal(t, http.StatusOK, get(e, t, podsPath).StatusCode, "positive control: an own gateway")
			before := e.api.Conns()
			e.session.PodIdentity = false
			res := get(e, t, podsPath)
			requireStatus(t, res, http.StatusServiceUnavailable, "ServiceUnavailable", "werbot: "+noPodIdentity)
			requireNone(t, res.Body, "the answer", token)
			require.Equal(t, before, e.api.Conns())

			e.session.PodIdentity = true
			t.Setenv("KUBERNETES_SERVICE_HOST", "")
			requireStatus(t, get(e, t, podsPath), http.StatusServiceUnavailable, "ServiceUnavailable", "werbot: "+kubeproxy.ErrNotInCluster.Error())
		})
	}
}

// A resource or a credential the gateway cannot read fails the session; the
// error names no credential.
func TestConnectorBadSetup(t *testing.T) {
	token := newToken()
	for name, change := range map[string]func(*gateway.Session){
		"config":     func(s *gateway.Session) { s.Resource.Config = []byte(`{`) },
		"credential": func(s *gateway.Session) { s.Secret.Value = []byte("{" + token) },
	} {
		e := newEnv(t, kubetest.Options{})
		e.session.Resource = resource(t, e.cfg)
		change(e.session)
		h, err := kubeproxy.New().Handler(t.Context(), e.session)
		require.Error(t, err, name)
		require.Nil(t, h, name)
		requireNone(t, err.Error(), "the error", token)
		_, served := e.stream(t)
		require.Error(t, wait(t, served, 5*time.Second), name)
		require.Zero(t, e.api.Conns())
	}
}
