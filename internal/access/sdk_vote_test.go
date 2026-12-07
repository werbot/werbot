package access_test

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// selfVoter is a hook that has the requester vote with v and keeps the
// error of AddVote in err; the creation goes on either way.
func selfVoter(svc *access.Service, v sdk.Vote, err *error) func(context.Context, pgx.Tx, sdk.Approval) error {
	return func(ctx context.Context, tx pgx.Tx, a sdk.Approval) error {
		v.UserID = a.RequesterUserID
		*err = svc.Approvals().AddVote(ctx, tx, a.ID, v)
		return nil
	}
}

// duration is the stored duration of approval id.
func (e ruleEnv) duration(t *testing.T, id uuid.UUID) time.Duration {
	t.Helper()
	var secs int64
	require.NoError(t, e.pool.QueryRow(bg, "SELECT coalesce(extract(epoch FROM duration), 0)::bigint FROM approval WHERE id = $1", id).Scan(&secs))
	return time.Duration(secs) * time.Second
}

// TestAddVoteOnCallSelf: an on-call requester's automatic vote approves a
// human access request under the core rule without four eyes, for at most
// GrantUntil; no approver is asked.
func TestAddVoteOnCallSelf(t *testing.T) {
	svc, pool, f, q, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	h, _ := hookOn(svc)
	var voteErr error
	until := time.Now().Add(30 * time.Minute)
	h.set(selfVoter(svc, sdk.Vote{Decision: sdk.VoteApprove, Via: sdk.ViaOnCall, GrantUntil: until}, &voteErr))

	a, err := svc.CreateRequest(bg, f.Principal(f.MemberID), access.CreateRequestInput{ResourceID: &f.ResourceID, Duration: 2 * time.Hour, Reason: "x"})
	require.NoError(t, err)
	require.NoError(t, voteErr)
	assert.Equal(t, access.StatusApproved, a.Status)
	assert.Equal(t, access.StatusApproved, status(t, pool, a.ID))
	for _, exp := range grants(t, pool, a.ID) {
		assert.WithinDuration(t, until, exp, time.Minute, "the grant ends at GrantUntil")
	}
	assert.NotEmpty(t, grants(t, pool, a.ID))
	var decidedBy *uuid.UUID
	var actorKind string
	require.NoError(t, pool.QueryRow(bg, `SELECT a.decided_by, e.actor_kind FROM approval a
		JOIN audit_event e ON e.target_id = a.id::text AND e.action = 'access.request.approve' WHERE a.id = $1`, a.ID).Scan(&decidedBy, &actorKind))
	assert.Nil(t, decidedBy)
	assert.Equal(t, "system", actorKind)
	assert.Equal(t, []map[string]any{{"kind": "access", "comment": "", "via": "oncall", "step": float64(0), "result": "approved"}},
		eventData(t, pool, "access.request.approve", a.ID))
	assert.Equal(t, []voteRow{{f.MemberID, 0, sdk.VoteApprove, sdk.ViaOnCall, ""}}, votes(t, pool, a.ID))
	assert.Empty(t, q.Of("access_request"), "no approver is asked")
	assert.Equal(t, []string{emailOf(t, pool, f.MemberID)}, q.To("access_decision"))
}

// TestAddVoteOnCallSelfRejected: the requester's automatic vote counts only
// on a human access request under the core rule without four eyes, with via
// oncall and a GrantUntil in the future; else it changes nothing.
func TestAddVoteOnCallSelfRejected(t *testing.T) {
	e := newRuleEnv(t)
	h, _ := hookOn(e.svc)
	var voteErr error
	vote := sdk.Vote{Decision: sdk.VoteApprove, Via: sdk.ViaOnCall, GrantUntil: time.Now().Add(time.Minute)}
	h.set(selfVoter(e.svc, vote, &voteErr))
	refused := func(name string, a access.Approval, err error) {
		t.Helper()
		require.NoError(t, err, name)
		assert.ErrorIs(t, voteErr, sdk.ErrNotEligible, name)
		assert.Equal(t, access.StatusPending, status(t, e.pool, a.ID), name)
		assert.Empty(t, votes(t, e.pool, a.ID), name)
		if a.Kind == access.KindAccess {
			assert.Equal(t, time.Hour, e.duration(t, a.ID), "%s: duration unchanged", name)
		}
	}
	a, err := e.request()
	refused("rule", a, err)

	setPolicy(t, e.pool, e.policy, "rule = NULL, four_eyes = true")
	a, err = e.request()
	refused("four eyes", a, err)
	setPolicy(t, e.pool, e.policy, "four_eyes = false")

	cmd, err := e.svc.RequestCommandApproval(bg, commandInput(e.f))
	refused("command", cmd, err)

	e.f.ApprovalPolicy(t, e.pool, "agents", access.ModeManual, onResource(e.f.ResourceID), `{"all_agents": true}`, noOne)
	run, err := e.svc.CreateRequest(bg, runPrincipal(t, e.pool, e.f, e.f.MemberID, "claude"),
		access.CreateRequestInput{ResourceID: &e.f.ResourceID, Duration: time.Hour, Reason: "x"})
	refused("agent", run, err)

	for name, v := range map[string]sdk.Vote{
		"via":         {Decision: sdk.VoteApprove, Via: "slack"},
		"grant until": {Decision: sdk.VoteApprove, Via: sdk.ViaOnCall, GrantUntil: time.Now().Add(-time.Minute)},
	} {
		h.set(selfVoter(e.svc, v, &voteErr))
		a, err = e.request()
		refused(name, a, err)
	}

	h.set(nil)
	later := e.pending(t)
	h.set(selfVoter(e.svc, vote, &voteErr))
	a, err = e.request()
	require.NoError(t, err)
	require.NoError(t, voteErr, "positive control")
	assert.Equal(t, access.StatusApproved, a.Status)

	disable(t, e.pool, e.f.OrgID, e.f.MemberID)
	v := vote
	v.UserID = e.f.MemberID
	voteErr = inOrg(e.pool, e.f.OrgID, func(tx pgx.Tx) error { return e.svc.Approvals().AddVote(bg, tx, later.ID, v) })
	refused("disabled requester", later, nil)
}

// TestAddVoteChecks: AddVote works only on an approval of the tx's
// organization, refuses a bad decision or via, and lets another user vote
// under the usual checks, as the system.
func TestAddVoteChecks(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, `{"users": ["`+f.OwnerID.String()+`"]}`)
	ap := svc.Approvals()
	a := pending(t, svc, f, f.MemberID)
	other := dbtest.Org(t, pool)
	vote := func(org uuid.UUID, v sdk.Vote) error {
		return inOrg(pool, org, func(tx pgx.Tx) error { return ap.AddVote(bg, tx, a.ID, v) })
	}
	owner := sdk.Vote{UserID: f.OwnerID, Decision: sdk.VoteApprove, Via: sdk.ViaOnCall}
	assert.ErrorIs(t, vote(other, owner), sdk.ErrNotFound, "another org's tx")
	assert.ErrorIs(t, dbx.System(bg, pool, dbx.ReasonModule, func(tx pgx.Tx) error { return ap.AddVote(bg, tx, a.ID, owner) }),
		sdk.ErrNotFound, "a tx of no org")
	assert.ErrorIs(t, vote(f.OrgID, sdk.Vote{UserID: f.OwnerID, Decision: "maybe", Via: sdk.ViaOnCall}), sdk.ErrInvalidArgument)
	assert.ErrorIs(t, vote(f.OrgID, sdk.Vote{UserID: f.OwnerID, Decision: sdk.VoteApprove, Via: "Bad"}), sdk.ErrInvalidArgument)
	for name, user := range map[string]uuid.UUID{"sees it, no right": f.AdminID, "does not see it": f.OtherMemberID} {
		assert.ErrorIs(t, vote(f.OrgID, sdk.Vote{UserID: user, Decision: sdk.VoteApprove, Via: sdk.ViaOnCall}), sdk.ErrNotEligible, name)
	}
	assert.Empty(t, votes(t, pool, a.ID))

	require.NoError(t, vote(f.OrgID, owner))
	assert.Equal(t, access.StatusApproved, status(t, pool, a.ID))
	var decidedBy *uuid.UUID
	require.NoError(t, pool.QueryRow(bg, "SELECT decided_by FROM approval WHERE id = $1", a.ID).Scan(&decidedBy))
	assert.Nil(t, decidedBy, "an automatic vote decides as the system")
	assert.ErrorIs(t, vote(f.OrgID, sdk.Vote{UserID: f.AdminID, Decision: sdk.VoteDeny, Via: sdk.ViaOnCall}), sdk.ErrNotPending)
}

// poolSettings reads the defaults through pool, as the identity service
// reads the organization settings.
type poolSettings struct{ pool *pgxpool.Pool }

func (p poolSettings) AccessSettings(ctx context.Context, orgID uuid.UUID) (access.Settings, error) {
	err := dbx.ReadInOrg(p.pool, orgID, uuid.Nil, func(rd *dbx.Read) error {
		var one int
		return rd.QueryRow(ctx, "SELECT 1").Scan(&one)
	})
	return access.Settings{GrantDefaultTTL: 8 * time.Hour, GrantMaxTTL: 14 * 24 * time.Hour,
		RequestPendingTTL: time.Hour, CommandApprovalTTL: 5 * time.Minute}, err
}

// TestAddVoteOneConnection: AddVote in a hook needs no connection but the
// creation tx's, so it decides on a pool of one connection.
func TestAddVoteOneConnection(t *testing.T) {
	_, pool, f, q, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	cfg := pool.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(bg, cfg)
	require.NoError(t, err)
	t.Cleanup(one.Close)
	svc := access.New(one, q, poolSettings{one}, access.Config{WebURL: "https://werbot.test"})
	h, _ := hookOn(svc)
	var voteErr error
	h.set(selfVoter(svc, sdk.Vote{Decision: sdk.VoteApprove, Via: sdk.ViaOnCall}, &voteErr))
	ctx, cancel := context.WithTimeout(bg, 5*time.Second)
	defer cancel()
	a, err := svc.CreateRequest(ctx, f.Principal(f.MemberID), access.CreateRequestInput{ResourceID: &f.ResourceID, Duration: time.Hour, Reason: "x"})
	require.NoError(t, err)
	require.NoError(t, voteErr)
	assert.Equal(t, access.StatusApproved, a.Status)
}

// TestAddVoteGrantUntilDecides: GrantUntil caps the grant of the vote that
// decides; on a vote that leaves the request pending it is refused, so a
// grant never outlives it.
func TestAddVoteGrantUntilDecides(t *testing.T) {
	e := newRuleEnv(t)
	a := e.pending(t)
	add := func(v sdk.Vote) error {
		return inOrg(e.pool, e.f.OrgID, func(tx pgx.Tx) error { return e.svc.Approvals().AddVote(bg, tx, a.ID, v) })
	}
	err := add(sdk.Vote{UserID: e.f.AdminID, Decision: sdk.VoteApprove, Via: sdk.ViaOnCall, GrantUntil: time.Now().Add(30 * time.Minute)})
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
	assert.Empty(t, votes(t, e.pool, a.ID))
	assert.Equal(t, time.Hour, e.duration(t, a.ID))
	require.NoError(t, add(sdk.Vote{UserID: e.f.AdminID, Decision: sdk.VoteApprove, Via: sdk.ViaOnCall}), "control: no GrantUntil")
	assert.Equal(t, access.StatusPending, status(t, e.pool, a.ID))
	until := time.Now().Add(30 * time.Minute)
	require.NoError(t, add(sdk.Vote{UserID: e.f.OwnerID, Decision: sdk.VoteApprove, Via: sdk.ViaOnCall, GrantUntil: until}), "the deciding vote")
	assert.Equal(t, access.StatusApproved, status(t, e.pool, a.ID))
	for _, exp := range grants(t, e.pool, a.ID) {
		assert.WithinDuration(t, until, exp, time.Minute)
	}
}

// TestAddVoteOrgGrantMax: AddVote judges the grant by the organization's
// grant_max_ttl read in the tx: a request longer than it is not approved,
// as in the UI.
func TestAddVoteOrgGrantMax(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	a := pending(t, svc, f, f.MemberID) // 2h
	_, err := pool.Exec(bg, "UPDATE org_setting SET grant_default_ttl = '1 hour', grant_max_ttl = '1 hour' WHERE org_id = $1", f.OrgID)
	require.NoError(t, err)
	err = inOrg(pool, f.OrgID, func(tx pgx.Tx) error {
		return svc.Approvals().AddVote(bg, tx, a.ID, sdk.Vote{UserID: f.OwnerID, Decision: sdk.VoteApprove, Via: sdk.ViaOnCall})
	})
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
	assert.ErrorContains(t, err, "duration exceeds 1h0m0s")
	assert.Equal(t, access.StatusPending, status(t, pool, a.ID))
	assert.Empty(t, grants(t, pool, a.ID))
}

// TestRuleVotesInOrder: a rule gets the votes as stored, by time and then
// user; two votes of one transaction tie on time.
func TestRuleVotesInOrder(t *testing.T) {
	e := newRuleEnv(t)
	users := []uuid.UUID{e.f.AdminID, e.f.OtherMemberID}
	slices.SortFunc(users, func(x, y uuid.UUID) int { return bytes.Compare(y[:], x[:]) })
	var seen []sdk.Vote
	e.rule.set(func(r *testRule) {
		r.evaluate = func(a sdk.Approval, _ json.RawMessage, votes []sdk.Vote) (sdk.Evaluation, error) {
			seen = votes
			return sdk.Evaluation{Status: sdk.ApprovalPending, Step: a.Step, Notify: users}, nil
		}
	})
	h, _ := hookOn(e.svc)
	h.set(func(ctx context.Context, tx pgx.Tx, a sdk.Approval) error {
		for _, u := range users { // descending
			if err := e.svc.Approvals().AddVote(ctx, tx, a.ID, sdk.Vote{UserID: u, Decision: sdk.VoteApprove, Via: "bot", Comment: "auto"}); err != nil {
				return err
			}
		}
		return nil
	})
	e.pending(t)
	require.Len(t, seen, 2)
	assert.Equal(t, []uuid.UUID{users[1], users[0]}, []uuid.UUID{seen[0].UserID, seen[1].UserID}, "ascending user on a tie")
	assert.Equal(t, seen[0].At, seen[1].At)
	for _, v := range seen {
		assert.Equal(t, sdk.Vote{UserID: v.UserID, Decision: sdk.VoteApprove, Via: "bot", Comment: "auto", At: v.At}, v)
	}
}
