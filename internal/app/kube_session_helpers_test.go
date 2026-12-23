package app

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
	"github.com/werbot/werbot/internal/platform/sshdgram"
)

const (
	kubePods  = "/api/v1/namespaces/default/pods"
	kubeFlood = "/api/v1/events" // a watch whose events do not stop
	kubeHost  = "https://prod." + e2eAppsDomain
)

// kubeStack is a tokenStack whose cluster "prod" is a fake API server on
// loopback. The team ops, whose member alice is, is the group ops there;
// everyone is in devs.
type kubeStack struct {
	*tokenStack
	kube   *kubetest.Server
	secret string       // the token of the kubeconfig
	events atomic.Int64 // of flood that the gateway took
	prod   uuid.UUID
	teams  werbotv1connect.TeamServiceClient
	ops    string
}

func startKube(t *testing.T) *kubeStack {
	t.Helper()
	ctx := context.Background()
	k := &kubeStack{tokenStack: startTokens(t), secret: "sa-" + strings.ReplaceAll(uuid.NewString(), "-", "")}
	k.kube = kubetest.New(t, kubetest.Options{Token: k.secret, Routes: map[string]http.HandlerFunc{"GET " + kubeFlood: k.flood}})
	k.teams = werbotv1connect.NewTeamServiceClient(k.web, k.url)
	team, err := k.teams.CreateTeam(ctx, connect.NewRequest(&werbotv1.CreateTeamRequest{Name: "ops"}))
	require.NoError(t, err)
	k.ops = team.Msg.GetTeam().GetId()
	_, err = k.teams.AddTeamMember(ctx, connect.NewRequest(&werbotv1.AddTeamMemberRequest{TeamId: k.ops, UserId: k.alice}))
	require.NoError(t, err)
	k.prod = k.createResource(t, k.gatewayID, "prod", "kubernetes", &kubernetesv1.Config{
		Mode: "kubeconfig", Server: k.kube.URL.String(), CaPem: k.kube.CA.PEM,
		GroupMap: []*kubernetesv1.GroupMapping{{TeamId: "*", Groups: []string{"devs"}}, {TeamId: k.ops, Groups: []string{"ops"}}},
	}, "", true)
	_, err = k.api.res.SetCredential(ctx, connect.NewRequest(&werbotv1.SetCredentialRequest{ResourceId: k.prod.String(), Kind: "kubeconfig",
		Value: []byte("current-context: c\ncontexts: [{name: c, context: {user: u}}]\nusers: [{name: u, user: {token: " + k.secret + "}}]\n")}))
	require.NoError(t, err)
	return k
}

// kubeToken is a new token of alice's CLI session for prod that the front serves.
func (k *kubeStack) kubeToken(t *testing.T) string {
	t.Helper()
	m, err := openToken(k.cli, k.prod)
	require.NoError(t, err)
	require.Equal(t, kubeHost, m.GetUrl())
	require.Eventually(t, func() bool { return k.pods(t, m.GetToken()).StatusCode == http.StatusOK }, settle, 50*time.Millisecond)
	return m.GetToken()
}

// pods lists the pods of prod through the front as kubectl does.
func (k *kubeStack) pods(t *testing.T, token string) reply {
	t.Helper()
	return k.get(t, http.Header{"Authorization": {"Bearer " + token}})
}

func (k *kubeStack) get(t *testing.T, h http.Header) reply {
	t.Helper()
	h.Set("Accept", "application/json")
	return do(t, k.browser(t, 0, nil), http.MethodGet, kubeHost+kubePods, h)
}

// tellLocalToken says on c what werbot connect says for a cluster: that its
// local port asks for a token. The gateway opens no stream to one without it.
func tellLocalToken(t *testing.T, c *gossh.Client) {
	t.Helper()
	ok, _, err := c.SendRequest(sshdgram.ResourceRequest, true, []byte(sshdgram.LocalTokenSign))
	require.NoError(t, err)
	require.True(t, ok)
}

// podsOver lists the pods over a stream of c, as werbot connect does.
func (k *kubeStack) podsOver(t *testing.T, c *gossh.Client) reply {
	t.Helper()
	tellLocalToken(t, c)
	nc, err := c.Dial("tcp", "prod:"+k.kube.URL.Port())
	require.NoError(t, err)
	defer nc.Close() //nolint:errcheck // test client
	_, err = io.WriteString(nc, "GET "+kubePods+" HTTP/1.1\r\nHost: prod\r\nConnection: close\r\n\r\n")
	require.NoError(t, err)
	res, err := http.ReadResponse(bufio.NewReader(nc), nil)
	require.NoError(t, err)
	defer res.Body.Close() //nolint:errcheck // test client
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return reply{StatusCode: res.StatusCode, Header: res.Header, Body: string(body)}
}

// lastSeen is the last request the cluster got.
func (k *kubeStack) lastSeen(t *testing.T) kubetest.Seen {
	t.Helper()
	got := k.sessionRequests()
	require.NotEmpty(t, got)
	return got[len(got)-1]
}

// sessionRequests are what the cluster got but for the questions of the rights
// check, which the gateway asks for itself and at any time.
func (k *kubeStack) sessionRequests() []kubetest.Seen {
	return slices.DeleteFunc(k.kube.Requests(), func(s kubetest.Seen) bool {
		return s.Path == "/version" || s.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews"
	})
}

// flood answers with events until its client leaves.
func (k *kubeStack) flood(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	for event := []byte(`{"type":"ADDED","object":"` + strings.Repeat("x", 32<<10) + "\"}\n"); ; {
		if _, err := w.Write(event); err != nil {
			return
		}
		k.events.Add(1)
	}
}

// floodStill waits until the gateway takes no more events for a while: it waits
// for a client that reads nothing, and no socket buffer grows any more.
func (k *kubeStack) floodStill(t *testing.T) {
	t.Helper()
	last, since := k.events.Load(), time.Now()
	require.Eventually(t, func() bool {
		if now := k.events.Load(); now != last {
			last, since = now, time.Now()
		}
		return time.Since(since) > 6*time.Second
	}, time.Minute, 50*time.Millisecond)
}

// organization is the organization of the stack.
func (k *kubeStack) organization(t *testing.T) (org uuid.UUID) {
	t.Helper()
	require.NoError(t, k.pool.QueryRow(context.Background(), "SELECT org_id FROM resource WHERE id = $1", k.prod).Scan(&org))
	return org
}

// insertToken is the token of a new app session of alice in org, from a CLI
// session she has there; expires and revoked are the SQL of its columns.
func (k *kubeStack) insertToken(t *testing.T, org, gw, resource uuid.UUID, expires, revoked string) string {
	t.Helper()
	ctx, token := context.Background(), "tok-"+uuid.NewString()
	_, err := k.pool.Exec(ctx, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member') ON CONFLICT DO NOTHING", org, k.alice)
	require.NoError(t, err)
	_, err = k.pool.Exec(ctx, `WITH c AS (INSERT INTO cli_session (org_id, user_id, client_id, refresh_hash, expires_at, absolute_expires_at)
			VALUES ($1, $2, 'werbot-cli', sha256(gen_random_uuid()::text::bytea), now() + interval '1 hour', now() + interval '1 day') RETURNING id)
		INSERT INTO app_session (org_id, user_id, gateway_id, resource_id, token_hash, cli_session_id, expires_at, revoked_at)
			SELECT $1, $2, $3, $4, sha256($5::text::bytea), c.id, `+expires+", "+revoked+" FROM c", org, k.alice, gw, resource, token)
	require.NoError(t, err)
	return token
}
