package tenancy

import (
	"bytes"
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
	"github.com/werbot/werbot/sdk"
)

const (
	callersPerOrg = 8 // of two organizations: more than the server has database connections
	callRounds    = 10
	earlyTeam     = "-early" // ends the name of a team whose call may end early
)

// TestConcurrentOrgs: people of A and of B, one of them a member of both, read
// and write at the same time through one server, while it loads their plans
// again and some of the calls are refused or end early. Every answer holds the
// caller's organization and nothing of the other one, the server logs no
// error, and at the end each organization has its own new teams, their events
// and its own active people, and no other change.
func TestConcurrentOrgs(t *testing.T) {
	log := &errorLog{}
	srv := werbottest.Start(t, werbottest.Options{Log: log, Plans: &werbottest.PlanMap{}})
	a, b := srv.NewOrg(t, "a"), srv.NewOrg(t, "b")
	quiet(t, srv.Pool, a)
	quiet(t, srv.Pool, b)
	both := memberOfBoth(t, srv, a, b)
	sides := []*side{newSide(t, srv, a, b), newSide(t, srv, b, a)}
	before := []map[string]string{Digest(t, srv.Pool, a.ID), Digest(t, srv.Pool, b.ID)}

	var wg sync.WaitGroup
	defer wg.Wait() // also when SetPlan ends the test
	for _, s := range sides {
		for i := range callersPerOrg {
			hc := srv.ClientAs(t, s.own, []uuid.UUID{s.own.Owner, both}[i%2])
			if s.own.ID == a.ID && i == 1 { // the server knows both from A before they come to B
				s.calls(t, hc, i)
				continue
			}
			wg.Go(func() { s.calls(t, hc, i) })
		}
	}
	for range callRounds {
		for _, s := range sides {
			srv.SetPlan(t, s.own.ID, planOf(s.own))
		}
	}
	wg.Wait()

	for i, s := range sides {
		s.rows(t, both)
		assert.EqualError(t, Changed(before[i], Digest(t, srv.Pool, s.own.ID)),
			"tenancy: B's data changed in audit_event, team, usage_daily, user_session", s.own.Name)
	}
	assert.Empty(t, log.all())
}

// memberOfBoth is an admin of a and of b; the name says nothing of either.
func memberOfBoth(t *testing.T, srv *werbottest.Server, a, b werbottest.Tenant) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, srv.Pool.QueryRow(t.Context(), `WITH u AS (INSERT INTO users (email, login, name, password_hash)
			VALUES ('both@example.com', 'both', 'both', 'x') RETURNING id),
		m AS (INSERT INTO membership (org_id, user_id, role) SELECT o, id, 'admin' FROM u, unnest($1::uuid[]) o)
		SELECT id FROM u`, []uuid.UUID{a.ID, b.ID}).Scan(&id))
	return id
}

// planOf is a plan with the name of tn.
func planOf(tn werbottest.Tenant) sdk.Plan { return sdk.Plan{Name: tn.Name, Features: sdk.Features()} }

// side is one organization of the test, as its callers see it.
type side struct {
	srv        *werbottest.Server
	own, other werbottest.Tenant
	foreign    trace        // of other
	hostKey    string       // of own's pool; the server opens it with own's key
	member     *http.Client // of own's member, who manages no teams
	methods    map[string]protoreflect.MethodDescriptor
	early      atomic.Int64 // calls that ended early
}

func newSide(t *testing.T, srv *werbottest.Server, own, other werbottest.Tenant) *side {
	t.Helper()
	srv.SetPlan(t, own.ID, planOf(own))
	s := &side{srv: srv, own: own, other: other, foreign: traceOf(Env{B: other}), member: srv.ClientAs(t, own, own.Member), methods: methods()}
	invSealedPool(func(t *testing.T, _ Env, _ protoreflect.MethodDescriptor) {
		t.Helper()
		res, err := werbotv1connect.NewGatewayServiceClient(srv.ClientAs(t, own, own.Owner), srv.URL).
			ListGateways(t.Context(), connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
		require.NoError(t, err)
		s.hostKey = res.Msg.GetGateways()[0].GetHostKey()
		require.NotEmpty(t, s.hostKey)
	})(t, Env{Srv: srv, A: own}, nil)
	return s
}

// orgCall is a call and what its caller expects.
type orgCall struct {
	method string       // "<Service>/<Method>"
	body   string       // protojson of the request; "": empty
	holds  string       // what the OK answer holds
	code   connect.Code // of a refusal; 0: OK
}

// teamName is the name of the team that caller i of s creates in round r.
func (s *side) teamName(i, r int) string { return fmt.Sprintf("%s-%d-%d", s.own.Name, i, r) }

// calls runs the rounds of caller i of s, up to the first wrong answer.
func (s *side) calls(t *testing.T, hc *http.Client, i int) {
	id := func(id uuid.UUID) string { return `{"id": "` + id.String() + `"}` }
	for r := range callRounds {
		name := s.teamName(i, r)
		team := `{"name": "` + name + `"}`
		early := &http.Client{Jar: hc.Jar, Timeout: time.Duration(1+(i+r)%10) * 2 * time.Millisecond}
		ok := s.ask(t, early, orgCall{method: "TeamService/CreateTeam", body: `{"name": "` + name + earlyTeam + `"}`, holds: name}) &&
			s.ask(t, early, orgCall{method: "TeamService/ListTeams", holds: s.own.Name}) &&
			s.ask(t, s.member, orgCall{method: "TeamService/CreateTeam", body: team, code: connect.CodePermissionDenied})
		for _, c := range []orgCall{
			{method: "TeamService/CreateTeam", body: team, holds: name},
			{method: "AuthService/GetSession", holds: s.own.Name},
			{method: "SystemService/GetFeatures", holds: s.own.Name}, // the plan
			{method: "GatewayService/ListGateways", holds: s.hostKey},
			{method: "ResourceService/GetResource", body: id(s.other.Resource), code: connect.CodeNotFound},
			{method: "ResourceService/GetResource", body: id(s.own.Resource), holds: s.own.Name},
			{method: "ResourceService/ListResources", holds: s.own.Resource.String()},
			{method: "TeamService/DeleteTeam", body: id(s.other.Team), code: connect.CodeNotFound},
			{method: "TeamService/ListTeams", holds: name},
			{method: "MemberService/ListMembers", holds: s.own.Member.String()},
			{method: "AuditService/ListEvents", body: `{"action": "resource.update"}`, holds: s.own.AuditEvent.String()},
		} {
			ok = ok && s.ask(t, hc, c)
		}
		if !ok {
			return
		}
	}
}

// ask sends c as hc and reports whether the answer is what c expects and holds
// nothing of the other organization. A client with a time limit may get no
// answer. It runs outside the goroutine of the test: no require.
func (s *side) ask(t *testing.T, hc *http.Client, c orgCall) bool {
	m := s.methods["/werbot.v1."+c.method]
	req := dynamicpb.NewMessage(m.Input())
	if !assert.NoError(t, protojson.Unmarshal([]byte(cmp.Or(c.body, "{}")), req), c.method) {
		return false
	}
	got := call(t, s.srv, probe{as: func(testing.TB) *http.Client { return hc }}, m, req)
	what := s.own.Name + ": " + c.method
	switch {
	case hc.Timeout > 0 && connect.CodeOf(got.err) == connect.CodeDeadlineExceeded:
		s.early.Add(1)
		return true
	case c.code != 0:
		return assert.Equal(t, c.code, connect.CodeOf(got.err), "%s: %v", what, got.err) && assert.NoError(t, attackErr(got, s.foreign), what)
	}
	return assert.NoError(t, got.err, what) && assert.Contains(t, got.body, c.holds, what) && assert.NoError(t, attackErr(got, s.foreign), what)
}

// rows checks what the calls left in s: the teams of its callers and none of
// a refused call or of the other organization, one event for each of them, and
// its owner and both as its active people.
func (s *side) rows(t *testing.T, both uuid.UUID) {
	t.Helper()
	want := []string{s.own.Name}
	for i := range callersPerOrg {
		for r := range callRounds {
			want = append(want, s.teamName(i, r))
		}
	}
	people := []uuid.UUID{s.own.Owner, both}
	var teams, early []string
	var events, ofTeams int
	var active []uuid.UUID
	require.NoError(t, s.srv.Pool.QueryRow(t.Context(), `SELECT
		(SELECT array_agg(name) FROM team WHERE org_id = $1 AND name NOT LIKE '%' || $2),
		(SELECT coalesce(array_agg(name), '{}') FROM team WHERE org_id = $1 AND name LIKE '%' || $2),
		(SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'team.create'),
		(SELECT count(*) FROM audit_event e JOIN team t ON t.org_id = e.org_id AND t.id::text = e.target_id
			WHERE e.org_id = $1 AND e.action = 'team.create' AND e.actor_user_id = ANY($3)),
		(SELECT array_agg(DISTINCT subject_id) FROM usage_daily WHERE org_id = $1)`,
		s.own.ID, earlyTeam, people).Scan(&teams, &early, &events, &ofTeams, &active))
	assert.ElementsMatch(t, want, teams)
	for _, name := range early {
		assert.True(t, strings.HasPrefix(name, s.own.Name), name)
	}
	created := len(teams) - 1 + len(early)
	assert.Equal(t, []int{created, created}, []int{events, ofTeams}, "one event for each new team")
	assert.ElementsMatch(t, people, active)
	assert.Positive(t, s.early.Load(), "control: calls ended early")
}

// errorLog keeps the error lines of the server's log.
type errorLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *errorLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"level":"ERROR"`)) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.lines = append(l.lines, string(p))
	}
	return len(p), nil
}

func (l *errorLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.lines)
}
