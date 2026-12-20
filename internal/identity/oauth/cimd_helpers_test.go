package oauth_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// docServer serves one client metadata document over TLS on /c.json and
// counts the requests. Its client_id is clientID.
type docServer struct {
	*httptest.Server
	clientID string
	hits     atomic.Int32
	mu       sync.Mutex
	status   int
	body     []byte
	headers  http.Header
}

// cimdServer starts a document server; doc builds the body from the
// client_id, headers are added to every answer.
func cimdServer(t *testing.T, doc func(clientID string) []byte, headers http.Header) *docServer {
	t.Helper()
	d := &docServer{status: http.StatusOK, headers: headers}
	d.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		d.hits.Add(1)
		d.mu.Lock()
		defer d.mu.Unlock()
		for k, v := range d.headers {
			w.Header()[k] = v
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(d.status)
		_, _ = w.Write(d.body)
	}))
	t.Cleanup(d.Close)
	d.clientID = d.URL + "/c.json"
	d.body = doc(d.clientID)
	return d
}

// answer changes what the server answers from now on.
func (d *docServer) answer(status int, body []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.status, d.body = status, body
}

// validDoc is cimdDoc as a docServer body builder.
func validDoc(clientID string) []byte { return cimdDoc(clientID, nil) }

// testHTTPClient trusts the document server's certificate and, like
// safehttp, never follows a redirect; it skips the special address check
// (the test servers are on loopback).
func (d *docServer) testHTTPClient() *http.Client {
	c := d.Client()
	c.Timeout = 5 * time.Second
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

// resolver is the CIMD resolver over d; no organization lists domains.
func (d *docServer) resolver(pool *pgxpool.Pool) oauth.ClientResolver {
	return oauth.NewCIMDResolver(pool, d.testHTTPClient(), nil)
}

// metadataRow is the oauth_client_metadata row of clientID.
type metadataRow struct {
	HasDoc  bool
	Error   *string
	Expires time.Duration // expires_at - now()
}

func readMetadataRow(t *testing.T, pool *pgxpool.Pool, clientID string) metadataRow {
	t.Helper()
	var r metadataRow
	var secs float64
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT document IS NOT NULL, error, extract(epoch FROM expires_at - now())::float8 FROM oauth_client_metadata WHERE client_id = $1`,
		clientID).Scan(&r.HasDoc, &r.Error, &secs))
	r.Expires = time.Duration(secs * float64(time.Second))
	return r
}

// cimdStand is a provider that serves CIMD clients from doc, with
// MCPResource <issuer>/mcp; consent creates the member's agent claude-code
// through agents.
type cimdStand struct {
	stand
	doc      *docServer
	resource string
	agents   *fakeAgents
}

func newCIMDStand(t *testing.T) cimdStand {
	t.Helper()
	return newCIMDStandWith(t, nil)
}

// newCIMDStandWith is newCIMDStand whose organizations list the client
// domains of allowed (nil: none).
func newCIMDStandWith(t *testing.T, allowed func(context.Context, uuid.UUID) ([]string, error)) cimdStand {
	t.Helper()
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	keys := loadKeys(t, app)
	doc := cimdServer(t, validDoc, nil)
	agents := newAgents(time.Hour)
	agents.limits = &werbotv1.AgentLimits{MaxActions: 7, MaxConcurrent: 2}
	p, srv := serveWith(t, app, keys, agents, "", oauth.NewCIMDResolver(app, doc.testHTTPClient(), allowed))
	fx := seedFixture(t, pool)
	agents.agentID = dbtest.Agent(t, pool, fx.OrgID, fx.MemberID, "claude-code")
	return cimdStand{stand: stand{p: p, keys: keys, key: keys.Signing(time.Now()), app: app, pool: pool, srv: srv, fx: fx}, doc: doc, resource: srv.URL + "/mcp", agents: agents}
}
