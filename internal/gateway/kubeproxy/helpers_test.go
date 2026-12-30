package kubeproxy_test

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// TestMain sets the proxy variables of the process, which net/http reads once:
// nothing of a session may follow them.
func TestMain(m *testing.M) {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		_ = os.Setenv(k, "http://proxy.example.test:3128")
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		_ = os.Unsetenv(k)
	}
	goleak.VerifyTestMain(m, clientPings)
}

const podsPath = "/api/v1/namespaces/default/pods"

var (
	aliceID   = uuid.MustParse("0194f3a0-0000-7000-8000-00000000a11c")
	opsTeam   = uuid.MustParse("0194f3a0-0000-7000-8000-000000000095")
	sessionID = uuid.MustParse("0194f3a0-0000-7000-8000-0000000005e5")
)

// newToken is a token of this test only.
func newToken() string { return "tok-" + strings.ReplaceAll(uuid.NewString(), "-", "") }

// kubeconfig is a credential whose user has the fields of user.
func kubeconfig(user string) gateway.Secret {
	return gateway.Secret{Kind: "kubeconfig", Value: []byte(`{"current-context":"c","contexts":[{"name":"c","context":{"user":"u"}}],` +
		`"users":[{"name":"u","user":{` + user + `}}]}`)}
}

func tokenConfig(token string) gateway.Secret { return kubeconfig(`"token":"` + token + `"`) }

func certConfig(certPEM, keyPEM []byte) gateway.Secret {
	return kubeconfig(`"client-certificate-data":"` + base64.StdEncoding.EncodeToString(certPEM) +
		`","client-key-data":"` + base64.StdEncoding.EncodeToString(keyPEM) + `"`)
}

// sink keeps the querylog lines.
type sink struct {
	gateway.RecordingSink
	drop  bool // of a benchmark: keep nothing
	mu    sync.Mutex
	lines []string
}

func (s *sink) Event(v any) error {
	b, err := json.Marshal(v)
	if s.drop {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, string(b))
	return err
}

// dials connects as a session does and counts. to, when set, is where every
// connection goes, whatever its address, and addrs keeps the addresses.
type dials struct {
	to    string
	mu    sync.Mutex
	n     int
	addrs []string
}

func (d *dials) dial(ctx context.Context, network, address string) (net.Conn, error) {
	d.mu.Lock()
	d.n++
	d.addrs = append(d.addrs, address)
	d.mu.Unlock()
	address = cmp.Or(d.to, address)
	var nd net.Dialer
	return nd.DialContext(ctx, network, address)
}

// env is one session of alice behind a front.
type env struct {
	api     *kubetest.Server
	cfg     *kubernetesv1.Config
	session *gateway.Session
	hooks   gateway.SessionHooks
	http2   bool // of the front: TLS and HTTP/2, as kubectl speaks
	dials   *dials
	sink    *sink
	front   *httptest.Server
	closeFn func()
}

// newEnv is a session to a fake API server that takes the token of the
// session's kubeconfig; its front starts with the first request (start).
func newEnv(t testing.TB, o kubetest.Options) *env {
	t.Helper()
	o.Token = newToken()
	e := &env{api: kubetest.New(t, o), dials: &dials{}, sink: &sink{RecordingSink: gateway.NopRecording(uuid.Nil, 0, 0, "")}}
	e.cfg = &kubernetesv1.Config{Mode: "kubeconfig", Server: e.api.URL.String(), CaPem: e.api.CA.PEM, GroupMap: []*kubernetesv1.GroupMapping{
		{TeamId: "*", Groups: []string{"devs"}}, {TeamId: opsTeam.String(), Groups: []string{"ops"}},
	}}
	e.session = &gateway.Session{ID: sessionID, Kind: gateway.KindHTTP, User: gateway.User{ID: aliceID, Login: "alice", TeamIDs: []uuid.UUID{opsTeam}},
		Secret: tokenConfig(o.Token), ClientIP: netip.MustParseAddr("198.51.100.7"), Dial: e.dials.dial, Recording: e.sink}
	e.hooks.Redact = e.session.Secret.Redact
	return e
}

// start serves the session; configure (nil: none) changes the server of the front.
func (e *env) start(t testing.TB, configure func(*http.Server)) {
	t.Helper()
	c, err := kubeproxy.NewCluster(e.cfg, kubeproxy.Access{Secret: e.session.Secret, Dial: e.session.Dial, PodIdentity: true})
	require.NoError(t, err)
	h, err := kubeproxy.NewHandler(gateway.WithHooks(context.Background(), e.hooks), e.session, c, e.cfg)
	require.NoError(t, err)
	e.front = httptest.NewUnstartedServer(h)
	if configure != nil {
		configure(e.front.Config)
	}
	if e.front.EnableHTTP2 = e.http2; e.http2 {
		e.front.StartTLS()
	} else {
		e.front.Start()
	}
	e.closeFn = sync.OnceFunc(func() {
		e.front.CloseClientConnections()
		e.front.Close()
		require.NoError(t, h.Close())
	})
	t.Cleanup(e.closeFn)
}

// do sends a request to the front.
func (e *env) do(t testing.TB, method, target, body string, headers ...string) answer {
	t.Helper()
	return read(t, e.open(t, method, target, body, headers...)) //nolint:bodyclose // read closes it
}

// answer is a whole answer.
type answer struct {
	StatusCode      int
	Header, Trailer http.Header
	Body            string
}

// read reads res to its end.
func read(t testing.TB, res *http.Response) answer {
	t.Helper()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	return answer{res.StatusCode, res.Header, res.Trailer, string(b)}
}

// open is do that leaves the body to the caller. A header is its name, which
// goes out as it is written, ": " and its value.
func (e *env) open(t testing.TB, method, target, body string, headers ...string) *http.Response {
	t.Helper()
	if e.front == nil {
		e.start(t, nil)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second) // a stream that brings nothing fails its test
	t.Cleanup(cancel)
	r, err := http.NewRequestWithContext(ctx, method, e.front.URL+target, strings.NewReader(body))
	require.NoError(t, err)
	for _, h := range headers {
		name, value, _ := strings.Cut(h, ": ")
		r.Header[name] = append(r.Header[name], value)
	}
	res, err := e.front.Client().Transport.RoundTrip(r)
	require.NoError(t, err)
	return res
}

// only is the one request the API server got since the test began.
func (e *env) only(t testing.TB) kubetest.Seen {
	t.Helper()
	got := e.api.Requests()
	require.Len(t, got, 1)
	return got[0]
}

// line is a querylog line as the tests read it.
type line struct {
	Kind, Decision, Command, Method, Path, Query, Error, Body string
	Status                                                    int
	FramesOut                                                 int `json:"frames_out"`
	Impersonated                                              *struct {
		User, UID string
		Groups    []string
	}
}

// journal ends the session and returns its querylog.
func (e *env) journal(t testing.TB) []line {
	t.Helper()
	e.closeFn()
	out := make([]line, len(e.sink.lines))
	for i, l := range e.sink.lines {
		require.NoError(t, json.Unmarshal([]byte(l), &out[i]))
	}
	return out
}

// lineOf is the one line of the journal that match takes. The line of an allowed request is
// written after its answer, so its place says nothing.
func (e *env) lineOf(t testing.TB, match func(l line) bool) line {
	t.Helper()
	got := slices.DeleteFunc(e.journal(t), func(l line) bool { return !match(l) })
	require.Len(t, got, 1)
	return got[0]
}

// refusals is the journal without the lines of the allowed requests. Such a line is written
// after the answer, so it can stand behind the refusal of a later request.
func (e *env) refusals(t testing.TB, allowed int) []line {
	t.Helper()
	all := e.journal(t)
	got := slices.DeleteFunc(slices.Clone(all), func(l line) bool { return l.Decision == "allow" })
	require.Len(t, got, len(all)-allowed)
	return got
}

// status is the Status in body.
type status struct {
	Kind, APIVersion, Status, Message, Reason string
	Code                                      int
}

// requireStatus checks an own answer of the gateway.
func requireStatus(t testing.TB, res answer, code int, reason, message string) {
	t.Helper()
	require.Equal(t, code, res.StatusCode)
	require.Equal(t, "application/json", res.Header.Get("Content-Type"))
	require.Equal(t, "no-store", res.Header.Get("Cache-Control"))
	require.Equal(t, gateway.GatewayMark, res.Header.Get(gateway.AnswerMark))
	var got status
	require.NoError(t, json.Unmarshal([]byte(res.Body), &got))
	require.Equal(t, status{Kind: "Status", APIVersion: "v1", Status: "Failure", Message: message, Reason: reason, Code: code}, got)
}

// requireNone fails when text has one of secrets, without printing either.
func requireNone(t testing.TB, text, where string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		require.NotEmpty(t, s)
		require.False(t, strings.Contains(text, s), "a secret is in %s", where)
	}
}

// kept are the lines the sink has so far.
func (s *sink) kept() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lines
}
