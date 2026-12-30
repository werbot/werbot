package relay

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/principal"
)

// sshIP is the client address of the relay tests.
const sshIP = "203.0.113.7"

// cli is a member with a CLI access token.
var cli = principal.Principal{UserID: uuid.New(), OrgID: uuid.New(), Role: principal.RoleMember, AuthMethod: principal.AuthMethodOAuth}

func (f *fakeTickets) CheckRelay(_ context.Context, _ principal.Principal, poolID uuid.UUID) error {
	if f.pool != uuid.Nil && poolID != f.pool {
		return fmt.Errorf("gateway pool not found: %w", apperr.ErrNotFound)
	}
	return f.checkErr
}

func (f *fakeTickets) CreateRelay(_ context.Context, _ principal.Principal, _, target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	id, inst, err := f.add(target)
	if err == nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		t := f.m[id]
		t.Mode = "relay"
		f.m[id] = t
	}
	return id, inst, err
}

func (s *spyTickets) CheckRelay(ctx context.Context, p principal.Principal, poolID uuid.UUID) error {
	s.record(fmt.Sprintf("check %s", poolID))
	return s.fakeTickets.CheckRelay(ctx, p, poolID)
}

func (s *spyTickets) CreateRelay(ctx context.Context, p principal.Principal, poolID, target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	s.record(fmt.Sprintf("relay %s %s %s", poolID, target, clientip.From(ctx)))
	return s.fakeTickets.CreateRelay(ctx, p, poolID, target)
}

// idleSSH is idleRelay with a rate limit that lets everything through.
func idleSSH(t *testing.T, err error) (*Relay, *spyTickets) {
	t.Helper()
	r, spy := idleRelay(t, err)
	r.allow = func(context.Context, string, int) (bool, error) { return true, nil }
	return r, spy
}

// sshRoute is r's SSH route with p as the request's principal (nil:
// unauthenticated), behind the server's client IP middleware: loopback is a
// trusted proxy, so a request names its client in X-Forwarded-For.
func sshRoute(r *Relay, p *principal.Principal) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /v1/ssh/{pool_id}", r.SSHHandler())
	return clientip.Middleware([]netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")})(
		http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if p != nil {
				req = req.WithContext(principal.With(req.Context(), *p))
			}
			mux.ServeHTTP(w, req)
		}))
}

func serveSSH(t *testing.T, r *Relay, p *principal.Principal) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(sshRoute(r, p))
	t.Cleanup(srv.Close)
	return srv
}

// dialSSH opens the relay of pool on srv as the client at ip.
func dialSSH(t testing.TB, srv *httptest.Server, pool, ip string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/ssh/"+pool,
		&websocket.DialOptions{HTTPHeader: http.Header{"X-Forwarded-For": {ip}}})
}

func mustSSH(t testing.TB, srv *httptest.Server, pool uuid.UUID) *websocket.Conn {
	t.Helper()
	c, _, err := dialSSH(t, srv, pool.String(), sshIP) //nolint:bodyclose // websocket.Dial owns the body
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.CloseNow() })
	return c
}

// answer is what refused a relay before the upgrade.
type answer struct {
	status int
	body   string
	header http.Header // without Date
}

func refusedSSH(t *testing.T, srv *httptest.Server, pool string) answer {
	t.Helper()
	_, res, err := dialSSH(t, srv, pool, sshIP) //nolint:bodyclose // websocket.Dial owns the body
	require.Error(t, err)
	require.NotNil(t, res, err)
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	h := res.Header.Clone()
	h.Del("Date")
	return answer{res.StatusCode, string(body), h}
}

// metric is the value of one series of r's registry; 0 when absent.
func metric(t testing.TB, r *Relay, series string) int64 {
	t.Helper()
	return metricOr(t, r, series, 0)
}

// metricOr is metric with the value of an absent series.
func metricOr(t testing.TB, r *Relay, series string, absent int64) int64 {
	t.Helper()
	rec := httptest.NewRecorder()
	r.reg.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	for line := range strings.Lines(rec.Body.String()) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), series+" "); ok {
			n, err := strconv.ParseInt(v, 10, 64)
			require.NoError(t, err)
			return n
		}
	}
	return absent
}

// streams is every slot r holds, of both kinds.
func streams(t testing.TB, r *Relay) int64 {
	return metric(t, r, `werbot_relay_streams{kind="web"}`) + metric(t, r, `werbot_relay_streams{kind="ssh"}`)
}

func rejected(t *testing.T, r *Relay, reason string) int64 {
	return metric(t, r, `werbot_relay_rejected_total{reason="`+reason+`"}`)
}

// streamsOf is the werbot_relay_streams series of kind; -1 when absent.
func streamsOf(t testing.TB, r *Relay, kind string) int64 {
	t.Helper()
	return metricOr(t, r, `werbot_relay_streams{kind="`+kind+`"}`, -1)
}
