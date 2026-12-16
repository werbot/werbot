package policy

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/rpcid"
	"github.com/werbot/werbot/internal/policy/geoiptest"
)

// countedTeams answers the teams of each user from a map and counts the calls per user.
type countedTeams struct {
	teams map[uuid.UUID][]uuid.UUID
	calls map[uuid.UUID]int
}

func (c *countedTeams) UserTeams(_ context.Context, _, userID uuid.UUID) ([]uuid.UUID, error) {
	c.calls[userID]++
	return c.teams[userID], nil
}

// monday10 is Monday 2026-11-09 10:00 UTC.
var monday10 = time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC)

func evaluate(t *testing.T, e env, drafts []Draft, reqs ...EvalRequest) []Decision {
	t.Helper()
	got, err := e.svc.Evaluate(e.ctx, e.org, drafts, reqs)
	require.NoError(t, err)
	require.Len(t, got, len(reqs))
	return got
}

func TestEvaluateBaseline(t *testing.T) {
	e, a1 := agentSetup(t)
	r := e.resource(t, e.org)
	e.bind(e.org, e.owner, r)
	pg := e.dbResource(t, e.org, false)
	e.bind(e.org, e.owner, pg)
	tcp := e.resource(t, e.org)
	e.res[e.org][2].Type = "tcp"
	e.bind(e.org, e.owner, tcp)
	bob, carol, team := dbtest.User(t, e.pool, e.org, "member"), dbtest.User(t, e.pool, e.org, "member"), uuid.New()
	e.binds[e.org] = append(e.binds[e.org], Binding{ID: uuid.New(), SubjectType: "team", SubjectID: team, ResourceID: &r})
	teams := &countedTeams{teams: map[uuid.UUID][]uuid.UUID{carol: {team}}, calls: map[uuid.UUID]int{}}
	e.svc.deps.Teams = teams
	rmRule, err := e.svc.CreateCommandRule(e.ctx, e.org, noRm(r))
	require.NoError(t, err)
	noDrop := noRm(pg)
	noDrop.Name = "no-drop"
	dropRule, err := e.svc.CreateCommandRule(e.ctx, e.org, noDrop)
	require.NoError(t, err)

	at := func(q EvalRequest) EvalRequest { q.IP, q.Time = ip10, monday10; return q }
	got := evaluate(t, e, nil,
		at(EvalRequest{UserID: e.owner, ResourceID: r, Op: OpConnect, Kind: "terminal"}),
		at(EvalRequest{UserID: bob, ResourceID: r, Op: OpConnect, Kind: "terminal"}),
		at(EvalRequest{UserID: carol, ResourceID: r, Op: OpConnect, Kind: "terminal"}),
		at(EvalRequest{UserID: e.owner, AgentID: &a1, ResourceID: r, Op: OpConnect, Kind: "terminal"}),
		at(EvalRequest{UserID: e.owner, ResourceID: r, Op: OpExec, Kind: "exec", Command: "ls", Classes: []string{"read"}}),
		at(EvalRequest{UserID: e.owner, ResourceID: r, Op: OpExec, Kind: "exec", Command: "rm -rf /", Classes: []string{"destructive"}}),
		at(EvalRequest{UserID: bob, ResourceID: r, Op: OpExec, Kind: "exec", Command: "ls", Classes: []string{"read"}}),
		at(EvalRequest{UserID: e.owner, ResourceID: pg, Op: OpQuery, Kind: "stream", Command: "SELECT 1", Classes: []string{"read"}, DBName: "app"}),
		at(EvalRequest{UserID: e.owner, ResourceID: pg, Op: OpQuery, Kind: "stream", Command: "DROP TABLE t", Classes: []string{"destructive"}, DBName: "app"}),
		at(EvalRequest{UserID: e.owner, ResourceID: pg, Op: OpExec, Kind: "exec", Command: "ls"}),
		at(EvalRequest{UserID: e.owner, ResourceID: tcp, Op: OpConnect, Kind: "stream"}),
		at(EvalRequest{UserID: e.owner, ResourceID: tcp, Op: OpExec, Kind: "exec", Command: "ls"}),
		at(EvalRequest{UserID: e.owner, ResourceID: r, Op: "shell"}),
		at(EvalRequest{UserID: e.owner, ResourceID: uuid.New(), Op: OpConnect}),
	)
	bind := e.binds[e.org][0].ID
	assert.Equal(t, Decision{Allow: true, Reasons: []string{"binding:" + bind.String()}}, got[0])
	assert.False(t, got[1].Allow, "no binding")
	assert.True(t, got[2].Allow, "a team binding with the user's teams")
	assert.False(t, got[3].Allow)
	assert.Contains(t, got[3].Reasons, "agent:baseline:terminal", "the agent passes twice")
	assert.True(t, got[4].Allow, "a positive control on the exec action")
	assert.Equal(t, Decision{Reasons: []string{"command:" + rmRule.ID.String()}, Message: "No rm"}, got[5])
	assert.Equal(t, got[1], got[6], "exec decides connect first")
	assert.True(t, got[7].Allow, "a positive control on the query action")
	assert.Equal(t, Decision{Reasons: []string{"command:" + dropRule.ID.String()}, Message: "No rm"}, got[8])
	assert.Equal(t, Decision{Reasons: []string{"unsupported_op"}}, got[9], "postgres has no exec action")
	assert.True(t, got[10].Allow, "a positive control on tcp")
	assert.Equal(t, Decision{Reasons: []string{"unsupported_op"}}, got[11], "tcp has no exec action")
	assert.Equal(t, Decision{Reasons: []string{"unsupported_op"}}, got[12], "unknown op")
	assert.Equal(t, Decision{Reasons: []string{"resource_not_found"}}, got[13])
	assert.Equal(t, map[uuid.UUID]int{e.owner: 1, bob: 1, carol: 1}, teams.calls, "teams once per user and call")
}

func TestEvaluateWithDraft(t *testing.T) {
	e := setup(t)
	r := e.resource(t, e.org)
	e.bind(e.org, e.owner, r)
	q := EvalRequest{UserID: e.owner, ResourceID: r, Op: OpConnect, IP: ip10, Time: monday10}
	draft := uuid.New()
	forbid := customDraft(t, draft, fmt.Sprintf(`forbid (principal == Werbot::User::%q, action, resource);`, e.owner), true)

	assert.True(t, evaluate(t, e, nil, q)[0].Allow, "the live policy allows")
	d := evaluate(t, e, []Draft{forbid}, q)[0]
	assert.False(t, d.Allow)
	assert.Contains(t, d.Reasons, "custom:"+draft.String()+":0")
	assert.True(t, evaluate(t, e, nil, q)[0].Allow, "the live policy still allows")
}

func TestEvaluateContext(t *testing.T) {
	e := setup(t)
	sched, mfa, country := e.resource(t, e.org), e.resource(t, e.org), e.resource(t, e.org)
	pg, pgMFA := e.dbResource(t, e.org, false), e.dbResource(t, e.org, false)
	for _, r := range []uuid.UUID{sched, mfa, country, pg, pgMFA} {
		e.bind(e.org, e.owner, r)
	}
	var slots []Slot
	for h := 9; h < 18; h++ {
		slots = append(slots, Slot{Weekday: 1, Hour: h})
	}
	require.NoError(t, e.svc.SetRules(e.ctx, e.org, ResourceRules{ResourceID: sched, Schedule: slots}))
	require.NoError(t, e.svc.SetRules(e.ctx, e.org, ResourceRules{ResourceID: country, Countries: []CountryRule{{Country: "DE", Effect: EffectAllow}}}))
	_, err := e.svc.CreateMFARule(e.ctx, e.org, MFARuleInput{Name: "mfa", Subjects: Subjects{AllUsers: true},
		Selector: Selector{ResourceIDs: []uuid.UUID{mfa, pgMFA}}, MaxAge: 5 * time.Minute, Strength: "any"})
	require.NoError(t, err)
	_, err = e.pool.Exec(context.Background(), "INSERT INTO ip_blocklist (cidr, source) VALUES ('203.0.113.0/24', 'test')")
	require.NoError(t, err)
	g, err := OpenGeoIP(geoiptest.MMDB(netip.MustParsePrefix("10.0.0.0/8"), "DE"))
	require.NoError(t, err)
	e.svc.geo.Store(&loadedGeoIP{GeoIP: g})

	q := func(r uuid.UUID, ip string, at time.Time) EvalRequest {
		return EvalRequest{UserID: e.owner, ResourceID: r, Op: OpConnect, IP: netip.MustParseAddr(ip), Time: at}
	}
	exec := func(r EvalRequest) EvalRequest {
		r.Op, r.Kind, r.Command, r.Classes = OpExec, "exec", "ls", []string{"read"}
		return r
	}
	query := func(r EvalRequest) EvalRequest {
		r.Op, r.Kind, r.Command, r.Classes, r.DBName = OpQuery, "stream", "SELECT 1", []string{"read"}, "app"
		return r
	}
	sunday3 := time.Date(2026, 11, 8, 3, 0, 0, 0, time.UTC)
	got := evaluate(t, e, nil, q(sched, "10.1.2.3", monday10), q(sched, "10.1.2.3", sunday3),
		q(sched, "203.0.114.7", monday10), q(sched, "203.0.113.7", monday10), q(sched, "::ffff:203.0.113.7", monday10),
		q(mfa, "10.1.2.3", monday10), q(country, "10.1.2.3", monday10), q(country, "198.51.100.1", monday10),
		exec(q(sched, "10.1.2.3", monday10)), exec(q(mfa, "10.1.2.3", monday10)),
		query(q(pg, "10.1.2.3", monday10)), query(q(pgMFA, "10.1.2.3", monday10)), q(pgMFA, "10.1.2.3", monday10))
	assert.True(t, got[0].Allow, "inside the schedule")
	assert.Contains(t, got[1].Reasons, "rule:schedule:"+sched.String())
	assert.True(t, got[2].Allow, "outside the blocked prefix")
	for _, d := range got[3:5] {
		assert.Equal(t, Decision{Reasons: []string{"blocklist"}}, d, "inside the blocked prefix, as IPBlocked")
	}
	assert.False(t, got[5].Allow, "no second factor")
	assert.Equal(t, []string{ObligationMFA}, got[5].Obligations)
	assert.True(t, got[6].Allow, "the country of the ip")
	assert.Contains(t, got[7].Reasons, "rule:country:"+country.String())
	assert.True(t, got[8].Allow, "a positive control on exec")
	assert.Equal(t, got[5], got[9], "exec decides connect first: the mfa rule of the connect action denies it")
	assert.True(t, got[10].Allow, "a positive control on query")
	assert.False(t, got[12].Allow)
	assert.Equal(t, got[12], got[11], "query decides connect first, as TestCommand")
}

// liveState is the policy rows of org and a digest of its compiled live snapshot.
func liveState(t *testing.T, e env) (rows, version string) {
	t.Helper()
	for _, table := range []string{"custom_policy", "command_rule", "mfa_rule", "access_binding", "resource_network_rule", "audit_event"} {
		var s string
		require.NoError(t, e.pool.QueryRow(context.Background(),
			fmt.Sprintf("SELECT coalesce(json_agg(t ORDER BY t::text), '[]')::text FROM %s t WHERE org_id = $1", table), e.org).Scan(&s))
		rows += table + s
	}
	snap, err := e.svc.Snapshot(e.ctx, e.org)
	require.NoError(t, err)
	ps, text, err := Compile(snap)
	require.NoError(t, err)
	ents, err := ps.EntitiesJSON()
	require.NoError(t, err)
	return rows, fmt.Sprintf("%x", sha256.Sum256(append([]byte(text), ents...)))
}

// Evaluate with a draft of every kind writes no row, sends no
// werbot_org_changed and leaves the live snapshot and its compiled version as they were.
func TestEvaluateDoesNotTouchLive(t *testing.T) {
	e := setup(t)
	r := e.resource(t, e.org)
	e.bind(e.org, e.owner, r)
	_, err := e.pool.Exec(context.Background(), "INSERT INTO access_binding (org_id, subject_type, subject_id, resource_id, created_by) VALUES ($1, 'user', $2, $3, $2)",
		e.org, e.owner, r)
	require.NoError(t, err)
	rule, err := e.svc.CreateCommandRule(e.ctx, e.org, noRm(r))
	require.NoError(t, err)
	require.NoError(t, e.svc.SetRules(e.ctx, e.org, ResourceRules{ResourceID: r, Networks: []NetworkRule{{CIDR: netip.MustParsePrefix("10.0.0.0/8"), Effect: EffectAllow}}}))
	conn, err := e.pool.Acquire(e.ctx)
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(e.ctx, "LISTEN werbot_org_changed")
	require.NoError(t, err)
	wait := func(d time.Duration) error {
		ctx, cancel := context.WithTimeout(e.ctx, d)
		defer cancel()
		_, err := conn.Conn().WaitForNotification(ctx)
		return err
	}
	// Positive control: a live write notifies this listener.
	live, err := e.svc.CreateCustomPolicy(e.ctx, e.org, CustomPolicyInput{Name: "live", Cedar: `forbid (principal, action, resource) when { context.port == 1 };`, Enabled: true})
	require.NoError(t, err)
	require.NoError(t, wait(5*time.Second))
	rows, version := liveState(t, e)

	q := EvalRequest{UserID: e.owner, ResourceID: r, Op: OpConnect, IP: ip10, Time: monday10}
	drafts := []Draft{
		customDraft(t, live.ID, forbidAll, true),
		{Kind: DraftCommandRule, ID: rule.ID, Delete: true},
		{Kind: DraftMFARule, ID: uuid.New(), Spec: spec(t, &werbotv1.CreateMFARuleRequest{Name: "m", Subjects: &werbotv1.Subjects{AllUsers: true},
			ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{r.String()}}, MaxAge: durationpb.New(time.Minute), Strength: "any"})},
		{Kind: DraftResourceRules, ID: r, Delete: true},
		{Kind: DraftBinding, ID: uuid.New(), Spec: spec(t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: e.owner.String(), ResourceId: r.String()})},
	}
	assert.True(t, evaluate(t, e, nil, q)[0].Allow)
	assert.False(t, evaluate(t, e, drafts, q)[0].Allow, "the drafts take effect")
	require.ErrorIs(t, wait(time.Second), context.DeadlineExceeded, "no werbot_org_changed")
	gotRows, gotVersion := liveState(t, e)
	assert.Equal(t, rows, gotRows, "no row written")
	assert.Equal(t, version, gotVersion, "the live snapshot is unchanged")
}

func TestEvaluateLimits(t *testing.T) {
	e := setup(t)
	got, err := e.svc.Evaluate(e.ctx, e.org, nil, make([]EvalRequest, MaxEvaluate))
	require.NoError(t, err, "a positive control at the limit")
	assert.Len(t, got, MaxEvaluate)
	_, err = e.svc.Evaluate(e.ctx, e.org, nil, make([]EvalRequest, MaxEvaluate+1))
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)

	_, err = e.svc.Evaluate(e.ctx, e.org, []Draft{{Kind: "x", ID: uuid.New()}}, nil)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "an invalid draft is refused, never skipped")
	assert.Contains(t, err.Error(), `draft 1: unknown kind "x"`)

	// A snapshot that does not compile is refused, with or without drafts.
	r := e.resource(t, e.org)
	e.binds[e.org] = []Binding{{ID: uuid.New(), SubjectType: "robot", SubjectID: e.owner, ResourceID: &r}}
	q := EvalRequest{UserID: e.owner, ResourceID: r, Op: OpConnect, IP: ip10}
	for _, drafts := range [][]Draft{{customDraft(t, uuid.New(), forbidAll, true)}, nil} {
		_, err = e.svc.Evaluate(e.ctx, e.org, drafts, []EvalRequest{q})
		require.ErrorIs(t, err, apperr.ErrInvalidArgument)
		assert.Contains(t, err.Error(), "drafts do not compile: ")
	}
}

// Input class "user or team outside the organization" in a draft: refused
// as the create RPCs refuse it; an absent id reads the same.
func TestEvaluateForeignRefs(t *testing.T) {
	e := setup(t)
	r := e.resource(t, e.org)
	member, orgB := dbtest.User(t, e.pool, e.org, "member"), dbtest.Org(t, e.pool)
	outsider := dbtest.User(t, e.pool, orgB, "owner")
	team, outTeam := dbtest.Team(t, e.pool, e.org, member), dbtest.Team(t, e.pool, orgB, outsider)
	q := EvalRequest{UserID: e.owner, ResourceID: r, Op: OpConnect, IP: ip10, Time: monday10}
	rule := func(users, teams []uuid.UUID) Draft {
		return Draft{Kind: DraftCommandRule, ID: uuid.New(), Spec: spec(t, &werbotv1.CreateCommandRuleRequest{Name: "r", Classes: []string{"write"}, Effect: "deny",
			Subjects: &werbotv1.Subjects{Users: rpcid.Strings(users), Teams: rpcid.Strings(teams)}, ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{r.String()}}})}
	}
	mfa := func(teams []uuid.UUID) Draft {
		return Draft{Kind: DraftMFARule, ID: uuid.New(), Spec: spec(t, &werbotv1.CreateMFARuleRequest{Name: "m", Subjects: &werbotv1.Subjects{Teams: rpcid.Strings(teams)},
			ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{r.String()}}, MaxAge: durationpb.New(time.Minute), Strength: "any"})}
	}
	bind := func(typ string, id uuid.UUID) Draft {
		return Draft{Kind: DraftBinding, ID: uuid.New(), Spec: spec(t, &werbotv1.CreateBindingRequest{SubjectType: typ, SubjectId: id.String(), ResourceId: r.String()})}
	}
	evaluate(t, e, []Draft{rule([]uuid.UUID{member}, []uuid.UUID{team}), mfa([]uuid.UUID{team}), bind("user", member), bind("team", team)}, q)

	for name, d := range map[string]Draft{"rule user": rule([]uuid.UUID{outsider}, nil), "rule absent user": rule([]uuid.UUID{uuid.New()}, nil),
		"rule team": rule(nil, []uuid.UUID{outTeam}), "mfa team": mfa([]uuid.UUID{outTeam}), "binding user": bind("user", outsider),
		"binding team": bind("team", outTeam), "binding absent": bind("user", uuid.New())} {
		_, err := e.svc.Evaluate(e.ctx, e.org, []Draft{bind("user", member), d}, []EvalRequest{q})
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
		assert.Contains(t, err.Error(), "draft 2: invalid argument: subject is not in organization", name)
	}
}
