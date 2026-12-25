package app

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/connectcli"
	"github.com/werbot/werbot/internal/e2e/cloudapi"
	"github.com/werbot/werbot/internal/gateway/httpproxy"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
)

// cloudToken is the credential of the fake cloud: no client may see it.
const cloudToken = "rt-k2-credential" //nolint:gosec // a synthetic marker

// sayPath of a fakeCloud answers with its say, byte for byte.
const sayPath = "/say"

// fakeCloud is the fake cloud API on a TLS listener of the loopback. It keeps
// every request as it came.
type fakeCloud struct {
	*httptest.Server
	mu  sync.Mutex
	say reply
	got []cloudRequest
}

type cloudRequest struct {
	line, body string // line is "<METHOD> <request URI>"
	header     http.Header
}

// String keeps the credential in the headers out of failure messages.
func (r cloudRequest) String() string { return r.line }

func startFakeCloud(t *testing.T) *fakeCloud {
	t.Helper()
	c, api := &fakeCloud{}, cloudapi.Handler()
	c.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.got = append(c.got, cloudRequest{r.Method + " " + r.RequestURI, string(body), r.Header.Clone()})
		say := c.say
		c.mu.Unlock()
		if r.URL.Path == sayPath {
			for k, vs := range say.Header {
				w.Header()[k] = vs
			}
			w.WriteHeader(say.StatusCode)
			_, _ = io.WriteString(w, say.Body)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		api.ServeHTTP(w, r)
	}))
	c.Config.ErrorLog = log.New(io.Discard, "", 0) // the health check of the gateway only connects
	c.StartTLS()
	t.Cleanup(c.Close)
	return c
}

// config is a site with preset in front of c.
func (c *fakeCloud) config(preset string) *sitev1.Config {
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Certificate().Raw})
	return &sitev1.Config{Upstream: c.URL, CaPem: string(ca), Preset: preset}
}

func (c *fakeCloud) setSay(r reply) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.say = r
}

// seen are the requests c received so far.
func (c *fakeCloud) seen() []cloudRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.got[:len(c.got):len(c.got)]
}

// setCredential sets the primary credential of resource; sessions opened
// later use it.
func (s *stack) setCredential(t *testing.T, resource uuid.UUID, kind, value string) {
	t.Helper()
	_, err := s.api.res.SetCredential(context.Background(), connect.NewRequest(&werbotv1.SetCredentialRequest{
		ResourceId: resource.String(), Kind: kind, Value: []byte(value)}))
	require.NoError(t, err)
}

// opsTeam is the id of a new team with alice in it; leave takes her out.
func (a *appsStack) opsTeam(t *testing.T) (id string, leave func()) {
	t.Helper()
	ctx, teams := context.Background(), werbotv1connect.NewTeamServiceClient(a.web, a.url)
	team, err := teams.CreateTeam(ctx, connect.NewRequest(&werbotv1.CreateTeamRequest{Name: "ops"}))
	require.NoError(t, err)
	id = team.Msg.GetTeam().GetId()
	_, err = teams.AddTeamMember(ctx, connect.NewRequest(&werbotv1.AddTeamMemberRequest{TeamId: id, UserId: a.alice}))
	require.NoError(t, err)
	return id, func() {
		t.Helper()
		_, err := teams.RemoveTeamMember(ctx, connect.NewRequest(&werbotv1.RemoveTeamMemberRequest{TeamId: id, UserId: a.alice}))
		require.NoError(t, err)
	}
}

// agent is a client of front 0 with a run token of alice's agent "e2e", once
// it may read host; the token is returned too.
func (a *appsStack) agent(t *testing.T, host string) (*http.Client, string) {
	t.Helper()
	_, p := a.cliLogin(t, false)
	token := (&agentRig{base: a.url, token: p.AccessToken}).runToken(t, "e2e")
	c := a.browser(t, 0, nil)
	c.Transport = withHeaders{c.Transport, http.Header{httpsfront.TokenHeader: {token}, "Accept": {"*/*"}}}
	require.Eventually(t, func() bool { // the binding reaches the front's snapshot after the route
		return do(t, c, http.MethodGet, "https://"+host+"/", nil).StatusCode == http.StatusOK
	}, 10*time.Second, 50*time.Millisecond, "positive control: an agent reads")
	return c, token
}

// withHeaders sends every request with h.
type withHeaders struct {
	rt http.RoundTripper
	h  http.Header
}

func (w withHeaders) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, vs := range w.h {
		r.Header[k] = vs
	}
	return w.rt.RoundTrip(r)
}

// localPort runs werbot connect to the site and returns a client that sends
// every request to its port with the port's token as a bearer token.
func (a *appsStack) localPort(t *testing.T, site string) *http.Client {
	t.Helper()
	a.resourceReady(t, site)
	port := freePort(t)
	sp, err := connectcli.ParseSpec(port + ":" + site)
	require.NoError(t, err)
	r := runConnect(t, connectcli.Config{Gateway: a.gwSSH, Login: "alice", Identity: a.addKeyFile(t),
		KnownHosts: filepath.Join(t.TempDir(), "known_hosts"), Specs: []connectcli.Spec{sp}})
	require.Eventually(t, func() bool { return localToken.MatchString(r.stdout.String()) }, 10*time.Second, 10*time.Millisecond)
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Timeout: 10 * time.Second, Transport: portTransport{tr, "127.0.0.1:" + port, localToken.FindStringSubmatch(r.stdout.String())[1]}}
}

type portTransport struct {
	rt          http.RoundTripper
	addr, token string
}

func (p portTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.Host = "http", p.addr, p.addr
	r.Header.Del("Origin") // a command line client sends none
	r.Header.Set("Authorization", "Bearer "+p.token)
	return p.rt.RoundTrip(r)
}

// refusal checks that the gateway refused res with class.
func refusal(t *testing.T, res reply, class string) {
	t.Helper()
	var body httpproxy.ErrorBody
	assert.Equal(t, http.StatusForbidden, res.StatusCode)
	assert.Equal(t, "gateway", res.Header.Get("Werbot-Answer"))
	require.NoError(t, json.Unmarshal([]byte(res.Body), &body))
	assert.Equal(t, []string{class}, body.Classes)
	assert.Empty(t, body.ApprovalID)
}

// drain sends GETs of u, eight at a time on one connection, until one gets a
// 429, which comes within limit; it returns how many went out.
func (a *appsStack) drain(t *testing.T, b *http.Client, u string, limit int64) int {
	t.Helper()
	c := h2(t, b)
	var sent, out atomic.Int64
	var over atomic.Bool
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for !over.Load() && sent.Add(1) <= limit {
				switch code := do(t, c, http.MethodGet, u, nil).StatusCode; code {
				case http.StatusOK:
					out.Add(1)
				case http.StatusTooManyRequests:
					over.Store(true)
				default:
					t.Errorf("status %d", code)
					return
				}
			}
		})
	}
	wg.Wait()
	require.True(t, over.Load(), "a 429 within %d requests", limit)
	return int(out.Load())
}
