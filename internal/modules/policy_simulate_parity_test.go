package modules

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector"
	_ "github.com/werbot/werbot/internal/connector/postgres" // registers "postgres": a type with a query action
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/sdk"
)

// legacySimulate is Simulate as it was before it decided one compiled policy
// at a time: two Evaluate calls over copies of the kept records, then
// compare; the oracle of TestSimulateParity.
func legacySimulate(ctx context.Context, h hostPolicy, orgID uuid.UUID, drafts []sdk.PolicyDraft, from, to time.Time) (sdk.Simulation, error) {
	recs, truncated, err := h.history.DecisionHistory(ctx, orgID, from, to, SimulatePerSource)
	if err != nil {
		return sdk.Simulation{}, err
	}
	var kept []sdk.RecordedDecision
	for _, r := range recs {
		if r.Op != sdk.OpExec || r.Command != connector.SFTPCommand {
			kept = append(kept, recordedDecision(r))
		}
	}
	reqs := make([]sdk.AccessRequest, len(kept))
	for i, r := range kept {
		reqs[i] = r.Request
	}
	before, err := h.Evaluate(ctx, orgID, nil, reqs)
	if err != nil {
		return sdk.Simulation{}, err
	}
	after, err := h.Evaluate(ctx, orgID, drafts, reqs)
	if err != nil {
		return sdk.Simulation{}, err
	}
	sim := legacyCompare(kept, before, after)
	sim.Skipped, sim.Truncated = len(recs)-len(kept), truncated
	return sim, nil
}

// legacyCompare is compare as it was: over slices of every record and decision.
func legacyCompare(recs []sdk.RecordedDecision, before, after []sdk.Decision) sdk.Simulation {
	sim := sdk.Simulation{Evaluated: len(recs)}
	for i, r := range recs {
		dir := direction(sdk.Outcome(before[i]), sdk.Outcome(after[i]))
		var n *int
		switch dir {
		case "":
			continue
		case sdk.BecameAllowed:
			n = &sim.BecameAllowed
		case sdk.BecameDenied:
			n = &sim.BecameDenied
		default:
			n = &sim.ObligationsChanged
		}
		if *n++; *n <= SimulateExamples {
			sim.Examples = append(sim.Examples, sdk.SimulationChange{Direction: dir, Record: r, Before: before[i], After: after[i]})
		}
	}
	return sim
}

func draftOf(t *testing.T, kind string, id uuid.UUID, m proto.Message) sdk.PolicyDraft {
	t.Helper()
	spec, err := protojson.Marshal(m)
	require.NoError(t, err)
	return sdk.PolicyDraft{Kind: kind, ID: id, Spec: spec}
}

// TestSimulateParity: Simulate gives what legacySimulate gives (counts,
// skipped, examples and their order) for drafts that remove and add access,
// add an obligation or fail to evaluate on some records, with more changes
// of one time than the example cap in every direction and records the kind
// filter skips.
func TestSimulateParity(t *testing.T) {
	w, pg, agent := parityWorld(t)
	h := hostPolicy{policy: w.cfg.Policy, history: w.cfg.History}
	at := seedParityHistory(t, w, pg, agent)
	res := w.f.ResourceID.String()
	bind := func(user uuid.UUID) sdk.PolicyDraft {
		return draftOf(t, sdk.PolicyDraftBinding, uuid.New(), &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: user.String(), ResourceId: res})
	}
	mfa := func(s *werbotv1.Subjects) sdk.PolicyDraft {
		return draftOf(t, sdk.PolicyDraftMFARule, uuid.New(), &werbotv1.CreateMFARuleRequest{Name: "m", Subjects: s,
			ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{res}}, MaxAge: durationpb.New(time.Minute), Strength: "any"})
	}
	// overflows on every exec record; the trial requests have no kind
	broken := draftOf(t, sdk.PolicyDraftCustom, uuid.New(), &werbotv1.CreateCustomPolicyRequest{Name: "overflow", Enabled: true,
		Cedar: `forbid (principal, action, resource) when { context.kind == "exec" && context.now * 9223372036854775807 > 0 };`})
	invalid := draftOf(t, sdk.PolicyDraftCustom, uuid.New(), &werbotv1.CreateCustomPolicyRequest{Name: "bad", Enabled: true, Cedar: "permit ("})
	from, to := at.Add(-time.Hour), time.Now().Add(time.Minute)

	var all []sdk.Simulation
	for name, drafts := range map[string][]sdk.PolicyDraft{
		"none": nil, "forbid": {forbid(t, w.f.MemberID)}, "bind": {bind(w.f.OtherMemberID)}, "mfa": {mfa(&werbotv1.Subjects{AllUsers: true})},
		"broken": {broken}, "invalid": {invalid},
		"cap": {forbid(t, w.f.MemberID), bind(w.f.OtherMemberID), bind(w.f.AdminID), mfa(&werbotv1.Subjects{Users: []string{w.f.AdminID.String()}}), broken},
	} {
		want, wantErr := legacySimulate(t.Context(), h, w.f.OrgID, drafts, from, to)
		got, err := h.Simulate(t.Context(), w.f.OrgID, drafts, from, to)
		if wantErr != nil {
			require.EqualError(t, err, wantErr.Error(), name)
			continue
		}
		require.NoError(t, err, name)
		require.Equal(t, want, got, name)
		all = append(all, got)
	}
	parityControls(t, all)
}

// paritySources add the active agents to policySources.
type paritySources struct {
	policySources
	agents []policy.SnapshotAgent
}

func (p paritySources) PolicyAgents(context.Context, uuid.UUID) ([]policy.SnapshotAgent, []uuid.UUID, error) {
	return p.agents, nil, nil
}

// parityWorld is a policyWorld whose snapshot also has a postgres resource,
// pg, bound to the member, for records of the queries source, and an
// active agent of the member.
func parityWorld(t *testing.T) (w policyWorld, pg, agent uuid.UUID) {
	t.Helper()
	w = newPolicyWorld(t)
	agent = dbtest.Agent(t, w.pool, w.f.OrgID, w.f.MemberID, "a1")
	pg = dbtest.Resource(t, w.pool, w.f.OrgID, "pg", nil)
	_, err := w.sys.Exec(t.Context(), "UPDATE resource SET type = 'postgres' WHERE id = $1", pg)
	require.NoError(t, err)
	src := paritySources{agents: []policy.SnapshotAgent{{ID: agent, SponsorID: w.f.MemberID, Status: "active"}}}
	src.policySources = policySources{res: []policy.SnapshotResource{{ID: w.f.ResourceID, Name: "web", Type: "ssh"}, {ID: pg, Name: "pg", Type: "postgres"}},
		binds: []policy.Binding{{ID: uuid.New(), SubjectType: "user", SubjectID: w.f.MemberID, ResourceID: &w.f.ResourceID},
			{ID: uuid.New(), SubjectType: "user", SubjectID: w.f.MemberID, ResourceID: &pg}}}
	w.cfg.Policy = policy.New(policy.Deps{Pool: w.pool, Resources: src, Bindings: src, Teams: src, Agents: src, Logger: slog.New(slog.DiscardHandler)})
	return w, pg, agent
}

// seedParityHistory records, at one time, 25 terminal and 25 exec sessions
// of the member, 25 terminal sessions of the other member and of the admin,
// 3 sftp sessions and 3 denials (one not a policy decision); a second later,
// a query of the member on pg and an exec session of the member's agent run
// (the newest records). It returns the first time.
func seedParityHistory(t *testing.T, w policyWorld, pg, agent uuid.UUID) time.Time {
	t.Helper()
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	_, err := w.sys.Exec(t.Context(), "SELECT werbot_month_partitions('audit_event', $1, $1)", at)
	require.NoError(t, err)
	var sess uuid.UUID
	require.NoError(t, w.sys.QueryRow(t.Context(), `INSERT INTO session (org_id, user_id, resource_id, gateway_id, gateway_instance_id,
		client_ip, started_at, kind) VALUES ($1, $2, $3, $4, $5, '10.0.0.1', $6, 'stream') RETURNING id`,
		w.f.OrgID, w.f.MemberID, pg, w.f.GatewayID, w.f.InstanceID, at.Add(-time.Minute)).Scan(&sess))
	_, err = w.sys.Exec(t.Context(), `INSERT INTO query_event (org_id, session_id, t, kind, text, db, classes, decision)
		VALUES ($1, $2, $3, 'query', 'SELECT 1', 'app', '{read}', 'allow')`, w.f.OrgID, sess, at.Add(time.Second))
	require.NoError(t, err)
	run := dbtest.AgentRun(t, w.pool, w.f.OrgID, agent, 10, 4)
	_, err = w.sys.Exec(t.Context(), `INSERT INTO session (org_id, user_id, resource_id, gateway_id, gateway_instance_id,
		client_ip, started_at, kind, command, agent_run_id) VALUES ($1, $2, $3, $4, $5, '10.0.0.1', $6, 'exec', 'uptime', $7)`,
		w.f.OrgID, w.f.MemberID, w.f.ResourceID, w.f.GatewayID, w.f.InstanceID, at.Add(time.Second), run)
	require.NoError(t, err)
	for range SimulateExamples + 5 {
		w.startSession(t, w.f.MemberID, at, "terminal", "")
		w.startSession(t, w.f.MemberID, at, "exec", "uptime")
		w.startSession(t, w.f.OtherMemberID, at, "terminal", "")
		w.startSession(t, w.f.AdminID, at, "terminal", "")
	}
	for range 3 {
		w.startSession(t, w.f.MemberID, at, "exec", connector.SFTPCommand)
	}
	for _, reason := range []string{"denied", "denied", "busy"} {
		_, err := w.sys.Exec(t.Context(), `INSERT INTO audit_event (org_id, actor_user_id, actor_kind, action, target_type, target_id, data, created_at)
			VALUES ($1, $2, 'user', 'session.deny', 'resource', $3, jsonb_build_object('reason', $4::text, 'kind', 'terminal'), $5)`,
			w.f.OrgID, w.f.OtherMemberID, w.f.ResourceID.String(), reason, at)
		require.NoError(t, err)
	}
	return at
}

// parityControls: the corpus exercises what TestSimulateParity claims.
func parityControls(t *testing.T, sims []sdk.Simulation) {
	t.Helper()
	var skipped, allowed, denied, obligations, errored, capped, queries, agents int
	for _, s := range sims {
		skipped, allowed, denied, obligations = skipped+s.Skipped, allowed+s.BecameAllowed, denied+s.BecameDenied, obligations+s.ObligationsChanged
		if len(s.Examples) == 3*SimulateExamples {
			capped++
		}
		for _, c := range s.Examples {
			q := c.Record.Request
			if q.Op == sdk.OpQuery && q.DBName == "app" && slices.Equal(q.Classes, []string{"read"}) {
				queries++
			}
			if q.AgentID != nil && q.RunID != nil {
				agents++
			}
			if slices.ContainsFunc(c.After.Reasons, func(r string) bool { return strings.HasPrefix(r, "error:custom:") }) {
				errored++
			}
		}
	}
	assert.Positive(t, skipped, "control: the kind filter skips records")
	assert.Positive(t, allowed, "control: a draft adds access")
	assert.Positive(t, denied, "control: a draft removes access")
	assert.Positive(t, obligations, "control: a draft adds an obligation")
	assert.Positive(t, errored, "control: a draft fails to evaluate on some records")
	assert.Positive(t, capped, "control: more changes of one time than the cap in every direction")
	assert.Positive(t, queries, "control: a record of the queries source, with its database and classes, changes")
	assert.Positive(t, agents, "control: a record of an agent's session, with its agent and run, changes")
}
