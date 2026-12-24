package app

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess"
	"github.com/werbot/werbot/sdk"
	sdkaudit "github.com/werbot/werbot/sdk/audit"
)

const testSink = "/werbot.v1.AuditSinkService/Test"

// sinkRig is the services behind the gate, with an audit sink of the customer and one of
// organization B whose place answers what fail says.
type sinkRig struct {
	supportServices
	h            http.Handler
	sink, bSink  uuid.UUID
	fail         error
	during       func() // runs in each delivery, when it is set
	deliveries   int
	eventsAtCall int // events support_access.test when the last delivery began
}

func newSinkRig(t *testing.T) *sinkRig {
	t.Helper()
	r := &sinkRig{supportServices: newSupportServices(t)}
	require.NoError(t, r.d.SinkKinds.Add(sdk.AuditSinkKind{Kind: "probe", Formats: []string{"ocsf"},
		Validate: func(json.RawMessage, []byte) error { return nil },
		Deliver: func(context.Context, sdkaudit.SinkConfig, []sdkaudit.Record) error {
			r.deliveries++
			r.eventsAtCall = r.events(t, r.sink)
			if r.during != nil {
				r.during()
			}
			return r.fail
		}}))
	b := dbtest.Seed(t, r.pool)
	create := func(p principal.Principal) uuid.UUID {
		s, _, err := r.d.Sinks.Create(t.Context(), p, audit.Sink{Name: "probe", Kind: "probe", Format: "ocsf", Categories: []string{"audit"},
			ConfigJSON: json.RawMessage(`{}`), Enabled: false}, "")
		require.NoError(t, err)
		return s.ID
	}
	r.sink, r.bSink = create(r.f.Principal(r.f.OwnerID)), create(b.Principal(b.OwnerID))
	mux := http.NewServeMux()
	r.d.mount(mux)
	r.h = supportaccess.Gate(mux, nil, r.d.Sessions.RecordedSession, r.d.Sessions.SupportLeft, r.pool, slog.New(slog.DiscardHandler))
	return r
}

// events counts the events of tests of sink by staff that have all they need.
func (r *sinkRig) events(t *testing.T, sink uuid.UUID) int {
	return countRows(t, r.sys, `SELECT count(*) FROM audit_event WHERE org_id = $1 AND actor_user_id = $2 AND action = 'support_access.test'
		AND target_id = $3 AND data->>'object' = $3 AND data->>'method' = 'AuditSinkService/Test' AND data->>'support_request_id' = $4`,
		r.f.OrgID, r.staff, sink.String(), r.request.String())
}

func (r *sinkRig) counted(t *testing.T) int {
	return countRows(t, r.sys, "SELECT coalesce(sum(count), 0) FROM rate_limit WHERE key LIKE 'support_test:%'")
}

func (r *sinkRig) person() principal.Principal {
	return principal.Principal{UserID: r.staff, OrgID: r.f.OrgID, Role: principal.RoleAdmin, SupportRequestID: &r.request}
}

func (r *sinkRig) ask(p principal.Principal, body string, header ...string) (int, string) {
	req := httptest.NewRequestWithContext(principal.With(context.Background(), p), http.MethodPost, testSink, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for h := range slices.Chunk(header, 2) {
		req.Header.Set(h[0], h[1])
	}
	res := httptest.NewRecorder()
	r.h.ServeHTTP(res, req)
	return res.Code, res.Body.String()
}

func idBody(id uuid.UUID) string { return `{"id": "` + id.String() + `"}` }

// TestSupportConnectionTests: support tests a stored connection of the customer: the
// event with the method and the object is there before the call, and the answer says
// only whether it worked.
func TestSupportConnectionTests(t *testing.T) {
	r := newSinkRig(t)
	dbtest.OneRateWindow(t, r.pool)
	admin := r.f.Principal(r.f.AdminID)
	const other = "secret-text of the other server"

	code, body := r.ask(r.person(), idBody(r.sink), "Accept-Encoding", "gzip")
	assert.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, `{"delivered": true}`, body)
	assert.Equal(t, []int{1, 1}, []int{r.deliveries, r.eventsAtCall}, "the event comes before the call")

	raw, err := proto.Marshal(&werbotv1.AuditSinkServiceTestRequest{Id: r.sink.String()})
	require.NoError(t, err)
	code, body = r.ask(r.person(), string(raw), "Content-Type", "application/proto")
	assert.Equal(t, http.StatusOK, code)
	var res werbotv1.AuditSinkServiceTestResponse
	require.NoError(t, proto.Unmarshal([]byte(body), &res))
	assert.True(t, res.GetDelivered())

	r.fail = errors.New(other)
	_, body = r.ask(admin, idBody(r.sink))
	assert.Contains(t, body, other, "control: the customer reads why")
	code, body = r.ask(r.person(), idBody(r.sink))
	assert.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, `{}`, body)
	assert.Equal(t, []int{4, 3}, []int{r.deliveries, r.eventsAtCall})

	bEvents := countRows(t, r.sys, "SELECT count(*) FROM audit_event WHERE org_id <> $1", r.f.OrgID)
	for _, id := range []uuid.UUID{r.bSink, uuid.New()} {
		code, body = r.ask(r.person(), idBody(id))
		assert.Equal(t, http.StatusBadRequest, code)
		assert.JSONEq(t, `{"code": "failed_precondition", "message": "connection test failed"}`, body, "a sink of B and none at all are the same")
		assert.Equal(t, 1, r.events(t, id))
	}
	assert.Equal(t, 4, r.deliveries)
	assert.Equal(t, bEvents, countRows(t, r.sys, "SELECT count(*) FROM audit_event WHERE org_id <> $1", r.f.OrgID))

	refuseEvents(t, r.pool, "support_access.test")
	code, _ = r.ask(r.person(), idBody(r.sink))
	assert.Equal(t, http.StatusServiceUnavailable, code, "no event")
	assert.Equal(t, 4, r.deliveries, "no call")
	r.ask(admin, idBody(r.sink))
	assert.Equal(t, 5, r.deliveries, "control: a test of the customer writes no such event")
}

// TestSupportConnectionTestShape: what the gate cannot read is refused before the limit,
// the event and the call: a compressed or long body, another protocol, a field that is
// not the object, an address, a role that may not test.
func TestSupportConnectionTestShape(t *testing.T) {
	r := newSinkRig(t)
	id := idBody(r.sink)
	member := r.person()
	member.Role = principal.RoleMember
	longest := id + strings.Repeat(" ", 4096-len(id))
	for _, c := range []struct {
		name   string
		p      principal.Principal
		body   string
		header []string
	}{
		{"compressed", r.person(), id, []string{"Content-Encoding", "gzip"}},
		{"longer than 4 KiB", r.person(), longest + " ", nil},
		{"gRPC", r.person(), id, []string{"Content-Type", "application/grpc+json"}},
		{"a stream", r.person(), id, []string{"Content-Type", "application/connect+json"}},
		{"no type", r.person(), id, []string{"Content-Type", ""}},
		{"one more field", r.person(), `{"id": "` + r.sink.String() + `", "url": "https://a.example.test"}`, nil},
		{"two objects", r.person(), `{"id": "` + r.bSink.String() + `", "id": "` + r.sink.String() + `"}`, nil},
		{"unknown field", r.person(), "\x0a\x24" + r.sink.String() + "\x12\x01y", []string{"Content-Type", "application/proto"}},
		{"an address", r.person(), `{"id": "https://a.example.test"}`, nil},
		{"no object", r.person(), `{}`, nil},
		{"a member", member, id, nil},
	} {
		_, body := r.ask(c.p, c.body, c.header...)
		if !strings.Contains(strings.Join(c.header, " "), "grpc") {
			assert.Contains(t, body, supportRefused, c.name)
		}
	}
	assert.Zero(t, r.deliveries)
	assert.Zero(t, r.counted(t))
	assert.Zero(t, countRows(t, r.sys, "SELECT count(*) FROM audit_event WHERE action = 'support_access.test'"))
	code, body := r.ask(r.person(), longest, "Content-Encoding", "identity", "Content-Type", "application/json; charset=utf-8")
	assert.Equal(t, http.StatusOK, code, "control: %s", body)
	assert.Equal(t, 1, r.deliveries)
}

// TestSupportConnectionTestObject: however the id is written, the event has it as the
// sink has it, and what is no id gets into no event. The limit is for an hour of the clock.
func TestSupportConnectionTestObject(t *testing.T) {
	r := newSinkRig(t)
	id := r.sink.String()
	for i, spelling := range []string{id, strings.ToUpper(id), strings.ReplaceAll(id, "-", "")} {
		code, body := r.ask(r.person(), `{"id": "`+spelling+`"}`)
		assert.Equal(t, http.StatusOK, code, "%s: %s", spelling, body)
		assert.Equal(t, []int{i + 1, i + 1}, []int{r.deliveries, r.events(t, r.sink)}, spelling)
	}
	_, body := r.ask(r.person(), `{"id": "approved-by-the-owner"}`)
	assert.Contains(t, body, supportRefused)
	assert.Equal(t, 3, countRows(t, r.sys, "SELECT count(*) FROM audit_event WHERE action = 'support_access.test'"))
	assert.Equal(t, 3, r.counted(t))
	assert.Zero(t, countRows(t, r.sys, `SELECT count(*) FROM rate_limit
		WHERE key LIKE 'support_test:%' AND extract(epoch FROM window_start)::bigint % 3600 <> 0`))
}

// TestSupportConnectionTestEnds: a test that runs when the access ends has its event,
// and support does not learn how it went.
func TestSupportConnectionTestEnds(t *testing.T) {
	r := newSinkRig(t)
	r.during = func() { dbtest.EndSupport(t, r.pool, r.request); time.Sleep(lookAgain) }
	code, body := r.ask(r.person(), idBody(r.sink))
	assert.Equal(t, http.StatusUnauthorized, code)
	assert.JSONEq(t, `{"code": "unauthenticated", "message": "unauthenticated"}`, body)
	assert.Equal(t, []int{1, 1}, []int{r.deliveries, r.events(t, r.sink)})
}

// TestSupportConnectionTestLimit: ten tests an hour for all of support in an
// organization. Tests of the customer neither count nor have a limit.
func TestSupportConnectionTestLimit(t *testing.T) {
	r := newSinkRig(t)
	dbtest.OneRateWindow(t, r.pool)
	admin := r.f.Principal(r.f.AdminID)
	for range 12 {
		code, _ := r.ask(admin, idBody(r.sink))
		require.Equal(t, http.StatusOK, code)
	}
	require.Zero(t, r.counted(t))
	for i := range 10 {
		code, _ := r.ask(r.person(), idBody(r.sink))
		require.Equal(t, http.StatusOK, code, "test %d", i+1)
	}
	code, body := r.ask(r.person(), idBody(r.sink))
	assert.Equal(t, http.StatusTooManyRequests, code)
	assert.JSONEq(t, `{"code": "resource_exhausted", "message": "too many connection tests: too many requests"}`, body)
	assert.Equal(t, []int{22, 10}, []int{r.deliveries, r.events(t, r.sink)}, "neither call nor event past the limit")
	assert.Equal(t, 1, countRows(t, r.sys, "SELECT count(*) FROM rate_limit WHERE key = $1", "support_test:"+r.f.OrgID.String()))
	assert.Equal(t, 1, countRows(t, r.sys, "SELECT count(*) FROM rate_limit WHERE key LIKE 'support_test:%'"), "B has its own limit")
	code, _ = r.ask(admin, idBody(r.sink))
	assert.Equal(t, http.StatusOK, code, "the customer goes on")
}
