package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/supportaccess"
)

const supportRefused = "not allowed for support access"

// refuseEvents makes every insert of the event action fail.
func refuseEvents(t *testing.T, pool *pgxpool.Pool, action string) {
	t.Helper()
	_, err := dbtest.OwnerPool(t, pool).Exec(t.Context(), `CREATE FUNCTION refuse_event() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'audit refused'; END $$;
		CREATE TRIGGER refuse_event BEFORE INSERT ON audit_event FOR EACH ROW WHEN (NEW.action = '`+action+`') EXECUTE FUNCTION refuse_event()`)
	require.NoError(t, err)
}

// firstByte calls fn before the first byte of an answer.
type firstByte struct {
	http.ResponseWriter
	fn func()
}

func (f *firstByte) WriteHeader(status int) {
	f.first()
	f.ResponseWriter.WriteHeader(status)
}

func (f *firstByte) Write(b []byte) (int, error) {
	f.first()
	return f.ResponseWriter.Write(b)
}

func (f *firstByte) first() {
	if f.fn != nil {
		f.fn()
		f.fn = nil
	}
}

// TestSupportReplayWritesFirst: a recording leaves the server for support only after
// session.replay, with the session and the access, is committed: for each request, a
// HEAD and a range too. Without the event nothing reads the recording. An emergency
// access opens none, and neither does the address in a browser. For an admin of the
// customer nothing changes, and organization B gets no event.
func TestSupportReplayWritesFirst(t *testing.T) {
	g := newOutageRig(t)
	g.record(t)
	require.Eventually(t, func() bool { return g.verified(t) }, 5*time.Second, 20*time.Millisecond)
	b := dbtest.Seed(t, g.pool)
	foreign := b.StartSession(t, g.pool, b.MemberID)
	staff, request := dbtest.NewSupport(t, g.pool, dbtest.Tenant{ID: g.f.OrgID, Name: "Customer"})
	dbtest.GrantSupport(t, g.pool, request)

	reads := 0
	replay := session.NewReplayHandler(g.sessions, g.rec, slog.New(slog.DiscardHandler))
	mux := http.NewServeMux()
	served := func(w http.ResponseWriter, r *http.Request) { reads++; replay.ServeHTTP(w, r) }
	mux.HandleFunc("GET /api/recordings/{file}", served)
	mux.HandleFunc("GET /api/sessions/{id}/live", served)
	h := supportaccess.Gate(mux, nil, g.sessions.RecordedSession, g.sessions.SupportLeft, g.pool, slog.New(slog.DiscardHandler))
	events := func() int {
		return countRows(t, g.sys, `SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'session.replay' AND actor_user_id = $2
			AND target_id = $3 AND data->>'session_id' = $3 AND data->>'support_request_id' = $4`, g.f.OrgID, staff, g.sid.String(), request.String())
	}
	all := func() int { return countRows(t, g.sys, "SELECT count(*) FROM audit_event") }
	person := principal.Principal{UserID: staff, OrgID: g.f.OrgID, Role: principal.RoleAdmin, SupportRequestID: &request}
	admin := g.f.Principal(g.f.AdminID)
	ask := func(p principal.Principal, method, path string, header ...string) (res *httptest.ResponseRecorder, atFirst int) {
		req := httptest.NewRequestWithContext(principal.With(context.Background(), p), method, path, nil)
		for h := range slices.Chunk(header, 2) {
			req.Header.Set(h[0], h[1])
		}
		res, atFirst = httptest.NewRecorder(), -1
		h.ServeHTTP(&firstByte{res, func() { atFirst = events() }}, req)
		return res, atFirst
	}

	want, _ := ask(admin, http.MethodGet, g.castPath())
	require.Equal(t, http.StatusOK, want.Code, "control")
	require.Contains(t, want.Body.String(), "werbot recording line")
	require.Zero(t, events())
	for i, c := range []struct{ method, header, value string }{
		{http.MethodGet, "", ""}, {http.MethodGet, "", ""}, {http.MethodHead, "", ""}, {http.MethodGet, "Range", "bytes=10-20"}, {http.MethodGet, "Sec-Fetch-Dest", "empty"},
	} {
		got, atFirst := ask(person, c.method, g.castPath(), c.header, c.value)
		assert.Equal(t, http.StatusOK, got.Code, c)
		assert.Equal(t, i+1, atFirst, "%v: the event of this request is there before the first byte", c)
		if c.method == http.MethodGet {
			assert.Equal(t, want.Body.Bytes(), got.Body.Bytes(), c)
		}
	}
	seen, before := events(), all()

	refused := func(name string, status int, p principal.Principal, method, path string, header ...string) {
		t.Helper()
		was := reads
		got, _ := ask(p, method, path, header...)
		assert.Equal(t, status, got.Code, name)
		assert.NotContains(t, got.Body.String(), "werbot recording", name)
		assert.Equal(t, was, reads, "%s: nothing reads the recording", name)
	}
	refused("the address in a browser", http.StatusForbidden, person, http.MethodGet, g.castPath(), "Sec-Fetch-Dest", "document")
	refused("a session of B", http.StatusNotFound, person, http.MethodGet, "/api/recordings/"+foreign.String()+".cast")
	refused("no session", http.StatusNotFound, person, http.MethodGet, "/api/recordings/"+uuid.NewString()+".cast")
	refused("no id", http.StatusNotFound, person, http.MethodGet, "/api/recordings/x.cast")
	for _, ext := range []string{".querylog", ".txt", ""} {
		refused("a name that no recording has: "+ext, http.StatusNotFound, person, http.MethodGet, "/api/recordings/"+g.sid.String()+ext)
	}
	member := person
	member.Role = principal.RoleMember
	refused("the session of somebody else, as a member", http.StatusNotFound, member, http.MethodGet, g.castPath())
	got, _ := ask(admin, http.MethodGet, g.castPath(), "Sec-Fetch-Dest", "document")
	assert.Equal(t, http.StatusOK, got.Code, "an admin of the customer may save the file")
	assert.Equal(t, []int{seen, before}, []int{events(), all()}, "a refusal is no view")

	_, err := g.sys.Exec(t.Context(), "UPDATE support_access_request SET emergency = true WHERE id = $1", request)
	require.NoError(t, err)
	for _, path := range []string{g.castPath(), "/api/sessions/" + g.sid.String() + "/live", "/api/recordings/" + foreign.String() + ".cast"} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			refused("emergency: "+method+" "+path, http.StatusForbidden, person, method, path)
		}
	}
	unknown := person
	unknown.SupportRequestID = new(uuid.New())
	refused("the access cannot be read", http.StatusServiceUnavailable, unknown, http.MethodGet, g.castPath())
	assert.Equal(t, before, all())

	_, err = g.sys.Exec(t.Context(), "UPDATE support_access_request SET emergency = false WHERE id = $1", request)
	require.NoError(t, err)
	refuseEvents(t, g.pool, "session.replay")
	refused("the event is not written", http.StatusServiceUnavailable, person, http.MethodGet, g.castPath())
	refused("the event is not written, HEAD", http.StatusServiceUnavailable, person, http.MethodHead, g.castPath())
	got, _ = ask(admin, http.MethodGet, g.castPath())
	assert.Equal(t, http.StatusOK, got.Code, "control: an admin of the customer writes no event")
	assert.Equal(t, before, all())
}

// TestSupportViewsOnServer: on a built server with a gateway support watches a live
// session of the customer and then its recording, each with its event; with an
// emergency access both are refused before the upgrade, and so is the seat of a moderator.
func TestSupportViewsOnServer(t *testing.T) {
	s := startStack(t)
	box := s.sshReady(t, "box")
	c := s.console(t, s.gwSSH, "alice+box")
	c.send("echo ready")
	c.expect("echo ready\r\n")
	sid := s.liveSession(t, "ssh", box)
	var org uuid.UUID
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT org_id FROM session WHERE id = $1", sid).Scan(&org))
	staff, request := dbtest.NewSupport(t, s.pool, dbtest.Tenant{ID: org, Name: "Customer"})
	dbtest.GrantSupport(t, s.pool, request)
	hc := clientIn(t, s.sys, org, staff)
	live, cast := "/api/sessions/"+sid.String()+"/live", "/api/recordings/"+sid.String()+".cast"
	events := func(action string) int {
		return s.count(t, `SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = $2 AND actor_user_id = $3 AND target_id = $4
			AND target_type = 'session' AND ip IS NOT NULL AND data->>'support_request_id' = $5`, org, action, staff, sid.String(), request.String())
	}
	emergency := func(on bool) {
		t.Helper()
		_, err := s.sys.Exec(t.Context(), "UPDATE support_access_request SET emergency = $2 WHERE id = $1", request, on)
		require.NoError(t, err)
	}
	refused := func(path string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, res, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(s.url, "http")+path, //nolint:bodyclose // websocket.Dial owns the body
			&websocket.DialOptions{HTTPClient: hc, HTTPHeader: http.Header{"Origin": {s.url}}})
		require.Error(t, err, path)
		require.NotNil(t, res, path)
		assert.Equal(t, http.StatusForbidden, res.StatusCode, path)
	}

	w := dialWSAs(t, s.url, hc, live)
	w.expectText(`{"type":"resize","cols":120,"rows":40}`)
	c.send("echo live")
	w.expect("echo live")
	assert.Equal(t, 1, events("session.observe"))
	require.NoError(t, w.conn.Close(websocket.StatusNormalClosure, ""))
	refused("/api/sessions/" + sid.String() + "/moderate?ticket=" + sid.String())
	emergency(true)
	refused(live)
	assert.Equal(t, 1, events("session.observe"))
	emergency(false)

	require.NoError(t, c.stdin.(io.Closer).Close())
	want := s.recording(t, sid.String())
	assert.Zero(t, events("session.replay"), "alice is no support")
	get := func() (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.url+cast, nil)
		require.NoError(t, err)
		res, err := hc.Do(req)
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		return res.StatusCode, string(b)
	}
	code, body := get()
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, want, body)
	assert.Equal(t, 1, events("session.replay"))
	emergency(true)
	code, body = get()
	assert.Equal(t, http.StatusForbidden, code)
	assert.Equal(t, supportRefused+"\n", body)
	assert.Equal(t, 1, events("session.replay"))
}
