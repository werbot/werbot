package app

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk"
)

const listTeams = "/werbot.v1.TeamService/ListTeams"

// limitedServer is a server with the plans of src, its log and the owners of two organizations.
type limitedServer struct {
	base, metrics string
	pool, sys     *pgxpool.Pool
	logs          *syncBuffer
	a, b          dbtest.Tenant
	inA, inB      *http.Client
}

func startLimitedServer(t *testing.T, ofA sdk.Plan) *limitedServer {
	t.Helper()
	pool, dbURL := dbtest.New(t)
	s := &limitedServer{pool: pool, sys: dbtest.SystemPool(t, pool), logs: &syncBuffer{}, a: dbtest.NewTenant(t, pool, "a"), b: dbtest.NewTenant(t, pool, "b")}
	s.inA, s.inB = clientIn(t, s.sys, s.a.ID, s.a.Owner), clientIn(t, s.sys, s.b.ID, s.b.Owner)
	src, httpAddr, metricsAddr := newPlanSource(), freeAddr(t), freeAddr(t)
	src.set(s.a.ID, ofA)
	s.metrics = "http://" + metricsAddr + "/metrics"
	s.base = startRunLogged(t, []string{"server"}, env(map[string]string{
		"WERBOT_DATABASE_URL": dbURL, "WERBOT_HTTP_ADDR": httpAddr, "WERBOT_PUBLIC_URL": "http://" + httpAddr, "WERBOT_METRICS_ADDR": metricsAddr,
		"WERBOT_SECRET_KEY": testSecretKey, "WERBOT_GATEWAY_ADDR": freeAddr(t), "WERBOT_DATA_DIR": t.TempDir(), "WERBOT_ENV": "development",
	}), Options{OrgPlans: src}, s.logs).healthy(t).api
	return s
}

// call sends one request to path and returns the answer.
func (s *limitedServer) call(t *testing.T, hc *http.Client, path, body string) (code int, text string, h http.Header) {
	t.Helper()
	res, err := hc.Post(s.base+path, "application/json", strings.NewReader(body))
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, string(raw), res.Header
}

// TestRequestLimitWired: the plan of A allows two requests a minute, over all paths of the API,
// those of modules too. B has no limit, and what is not of the API goes on.
func TestRequestLimitWired(t *testing.T) {
	s := startLimitedServer(t, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitAPIRate: 2}})
	code, body, _ := s.call(t, s.inA, listTeams, "{}")
	require.Equal(t, http.StatusOK, code, body)
	code, _, _ = s.call(t, s.inA, "/werbot.ee.v1.CompatService/Get", "{}")
	require.NotEqual(t, http.StatusTooManyRequests, code)
	for _, path := range []string{listTeams, "/werbot.ee.v1.CompatService/Get", "/api/ee/compat/"} {
		code, body, h := s.call(t, s.inA, path, "{}")
		assert.Equal(t, http.StatusTooManyRequests, code, path)
		assert.Contains(t, body, "too many requests", path)
		assert.Equal(t, "30", h.Get("Retry-After"), path)
	}
	code, _ = get(t, s.base+"/healthz")
	assert.Equal(t, http.StatusOK, code)
	for range 10 {
		code, body, _ := s.call(t, s.inB, listTeams, "{}")
		require.Equal(t, http.StatusOK, code, body)
	}
}

// TestStatementTimeoutOfPlan: a statement of A that waits longer than the plan allows gets the
// answer of every busy database, without a word of SQL, and changes nothing. B waits on and gets
// through. The line of the log names A.
func TestStatementTimeoutOfPlan(t *testing.T) {
	s := startLimitedServer(t, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitStatementTimeoutMS: 1000}})
	teamA, teamB := dbtest.Team(t, s.pool, s.a.ID), dbtest.Team(t, s.pool, s.b.ID)
	rename := func(hc *http.Client, team uuid.UUID, name string) (int, string, http.Header) {
		return s.call(t, hc, "/werbot.v1.TeamService/RenameTeam", `{"id":"`+team.String()+`","name":"`+name+`"}`)
	}
	code, body, _ := rename(s.inA, teamA, "before")
	require.Equal(t, http.StatusOK, code, body)

	held, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer held.Rollback(context.Background()) //nolint:errcheck // the end of the test
	_, err = held.Exec(t.Context(), "SELECT FROM team WHERE id = ANY($1) FOR UPDATE", []uuid.UUID{teamA, teamB})
	require.NoError(t, err)
	other := make(chan int, 1)
	go func() {
		res, err := s.inB.Post(s.base+"/werbot.v1.TeamService/RenameTeam", "application/json", strings.NewReader(`{"id":"`+teamB.String()+`","name":"after"}`))
		if err != nil {
			other <- 0
			return
		}
		_ = res.Body.Close()
		other <- res.StatusCode
	}()
	begin := time.Now()
	code, body, h := rename(s.inA, teamA, "after")
	require.InDelta(t, 1000, time.Since(begin).Milliseconds(), 900)
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.JSONEq(t, `{"code":"unavailable","message":"busy, try again later"}`, body)
	assert.Equal(t, "5", h.Get("Retry-After"))
	select {
	case code := <-other:
		require.Fail(t, "B did not wait", code)
	case <-time.After(time.Second):
	}
	require.NoError(t, held.Rollback(t.Context()))
	assert.Equal(t, http.StatusOK, <-other)
	var a, b string
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT a.name, b.name FROM team a, team b WHERE a.id = $1 AND b.id = $2", teamA, teamB).Scan(&a, &b))
	assert.Equal(t, []string{"before", "after"}, []string{a, b})

	assert.Regexp(t, `"msg":"rpc given up, a statement took longer than its limit".*"werbot.org_id":"`+s.a.ID.String()+`"`, s.logs.String())
}

// TestMetricsNoOrgLabels: no metric of the server but werbot_org_top_requests names an organization.
func TestMetricsNoOrgLabels(t *testing.T) {
	s := startLimitedServer(t, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitAPIRate: 1}})
	for range 3 {
		s.call(t, s.inA, listTeams, "{}")
		s.call(t, s.inB, listTeams, "{}")
	}
	code, out := get(t, s.metrics)
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, out, `werbot_ratelimit_rejected_total{kind="org"} 2`+"\n")
	assert.Contains(t, out, "# TYPE werbot_org_top_requests gauge\n")
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "werbot_org_top_requests{") {
			continue
		}
		assert.NotContains(t, line, s.a.ID.String())
		assert.NotContains(t, line, s.b.ID.String())
		assert.NotRegexp(t, regexp.MustCompile(`[{,]org[a-z_]*=`), line)
	}
}

// TestOwnerEndsTheAgent: an agent has used up all requests of the organization, those of the
// owner too. The owner still finds its session and its run and ends both; the agent cannot.
func TestOwnerEndsTheAgent(t *testing.T) {
	src, ctx := newPlanSource(), t.Context()
	r := startAgentRig(t, sdk.Module{Name: "cloud", Init: func(_ context.Context, h sdk.Host) error { h.AddOrgPlans(src); return nil }})
	run := r.runToken(t, "claude")
	runs, err := r.agents().ListRuns(ctx, connect.NewRequest(&werbotv1.ListRunsRequest{}))
	require.NoError(t, err)
	require.Len(t, runs.Msg.GetRuns(), 1)
	runID := runs.Msg.GetRuns()[0].GetId()
	var org, owner uuid.UUID
	require.NoError(t, r.sys.QueryRow(ctx, "SELECT org_id, sponsor_user_id FROM agent_run WHERE id = $1", runID).Scan(&org, &owner))
	f := dbtest.Fixture{OrgID: org, ResourceID: dbtest.Resource(t, r.pool, org, "srv", nil), GatewayID: dbtest.Gateway(t, r.pool, org, "gw")}
	f.InstanceID = dbtest.Instance(t, r.pool, org, f.GatewayID)
	session := f.StartSession(t, r.pool, owner)
	_, err = r.sys.Exec(ctx, "UPDATE session SET agent_run_id = $1 WHERE id = $2", runID, session)
	require.NoError(t, err)

	src.set(org, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitAPIRate: 6}})
	_, err = r.sys.Exec(ctx, "SELECT pg_notify($1, $2)", pgnotify.OrgPlanChanged, org.String())
	require.NoError(t, err)
	asAgent := werbotv1connect.NewAgentServiceClient(http.DefaultClient, r.base)
	require.Eventually(t, func() bool {
		_, err := asAgent.EndRun(ctx, withBearer(&werbotv1.EndRunRequest{Id: uuid.NewString()}, run))
		return connect.CodeOf(err) == connect.CodeResourceExhausted
	}, 10*time.Second, 10*time.Millisecond, "the loop of the agent")

	_, err = r.agents().ListAgents(ctx, connect.NewRequest(&werbotv1.ListAgentsRequest{}))
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err), "control: the owner has no request left")
	sessions := werbotv1connect.NewSessionServiceClient(r.web, r.base)
	mine, err := werbotv1connect.NewAuthServiceClient(r.web, r.base).ListMyOrganizations(ctx, connect.NewRequest(&werbotv1.ListMyOrganizationsRequest{}))
	require.NoError(t, err)
	require.Len(t, mine.Msg.GetOrganizations(), 1, "the way to another organization")
	open, err := sessions.ListSessions(ctx, connect.NewRequest(&werbotv1.ListSessionsRequest{}))
	require.NoError(t, err)
	require.Len(t, open.Msg.GetSessions(), 1)
	require.Equal(t, session.String(), open.Msg.GetSessions()[0].GetId())
	_, err = sessions.TerminateSession(ctx, connect.NewRequest(&werbotv1.TerminateSessionRequest{Id: open.Msg.GetSessions()[0].GetId(), Reason: "loop"}))
	require.NoError(t, err)
	runs, err = r.agents().ListRuns(ctx, connect.NewRequest(&werbotv1.ListRunsRequest{}))
	require.NoError(t, err)
	require.Len(t, runs.Msg.GetRuns(), 1)
	_, err = r.agents().EndRun(ctx, connect.NewRequest(&werbotv1.EndRunRequest{Id: runs.Msg.GetRuns()[0].GetId()}))
	require.NoError(t, err)
	assert.Equal(t, 1, terminated(t, r.sys, session))
	var status string
	require.NoError(t, r.sys.QueryRow(ctx, "SELECT status FROM agent_run WHERE id = $1", runID).Scan(&status))
	assert.NotEqual(t, "running", status)
}

// terminated is how many events say that session was asked to end.
func terminated(t *testing.T, sys *pgxpool.Pool, session uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, sys.QueryRow(t.Context(), "SELECT count(*) FROM audit_event WHERE action = 'session.terminate' AND target_id = $1", session.String()).Scan(&n))
	return n
}

// TestMemberLoopLeavesTheOwner: a member uses up what they can end accesses with, and no more:
// the owner still ends a session.
func TestMemberLoopLeavesTheOwner(t *testing.T) {
	s := startLimitedServer(t, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitAPIRate: 2}})
	const getSession, terminate = "/werbot.v1.AuthService/GetSession", "/werbot.v1.SessionService/TerminateSession"
	member, body := clientIn(t, s.sys, s.a.ID, s.a.Member), `{"id":"`+s.a.Session.String()+`","reason":"loop"}`
	_, err := s.sys.Exec(t.Context(), "UPDATE session SET ended_at = NULL WHERE id = $1", s.a.Session)
	require.NoError(t, err)
	for range 2 {
		code, text, _ := s.call(t, member, getSession, "{}")
		require.Equal(t, http.StatusOK, code, text)
	}
	for _, path := range []string{getSession, terminate} {
		code, _, _ := s.call(t, member, path, body)
		require.Equal(t, http.StatusTooManyRequests, code, path)
	}
	code, text, _ := s.call(t, s.inA, terminate, body)
	assert.Equal(t, http.StatusOK, code, text)
	assert.Equal(t, 1, terminated(t, s.sys, s.a.Session))
}

// TestEndsAccessNames: every name exists, and who has a second factor can give it for what asks
// for one. CloudOperatorService and CloudService are of werbot-ee.
func TestEndsAccessNames(t *testing.T) {
	exists := func(path string) bool {
		d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(strings.ReplaceAll(strings.Trim(path, "/"), "/", ".")))
		return err == nil && d != nil
	}
	fresh, asks := freshMFAProcedures(), 0
	for path := range endAccess {
		assert.True(t, exists(path), path)
		assert.True(t, endsAccess(path), path)
		if fresh[path] {
			asks++
		}
	}
	assert.Positive(t, asks)
	assert.True(t, endsAccess(werbotv1connect.AuthServiceBeginStepUpProcedure) && endsAccess(werbotv1connect.AuthServiceCompleteStepUpProcedure))
	assert.True(t, exists(operatorServices[0]) && exists(operatorServices[1]))
	assert.True(t, endsAccess(werbotv1connect.InstanceServiceSuspendOrganizationProcedure))
	assert.True(t, endsAccess("/werbot.ee.v1.CloudOperatorService/ListAbuse"))
	assert.True(t, endsAccess("/werbot.ee.v1.CloudService/ListPlans"))
	assert.False(t, exists("/werbot.v1.AuthService/Gone"), "control")
	for _, path := range []string{listTeams, "/werbot.v1.AuthService/", "/werbot.v1.AuthService/Logout/", "/werbot.ee.v1.CloudOperatorServices/X", "/werbot.ee.v1.CloudService/GetPlan", "/api/exports/x", ""} {
		assert.False(t, endsAccess(path), path)
	}
}

// TestContextOrg: a request is of the organization of its caller, a job of its own, and a
// request without a caller of none.
func TestContextOrg(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	job := tenancy.WithOrg(t.Context(), b)
	assert.Equal(t, a, contextOrg(principal.With(t.Context(), principal.Principal{OrgID: a})))
	assert.Equal(t, b, contextOrg(job))
	assert.Equal(t, a, contextOrg(principal.With(job, principal.Principal{OrgID: a})))
	assert.Equal(t, uuid.Nil, contextOrg(t.Context()))
}
