package access_test

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// testRule is a module approval rule whose answers a test programs; nil
// funcs answer: snapshot {"v":1}, eligible true, evaluate needs approvals
// of two people and notifies admin and the other member.
type testRule struct {
	name     string
	mu       sync.Mutex
	snapshot func(orgID, policyID uuid.UUID) (json.RawMessage, error)
	evaluate func(a sdk.Approval, snap json.RawMessage, votes []sdk.Vote) (sdk.Evaluation, error)
	eligible func(a sdk.Approval, user uuid.UUID) (bool, error)
	notify   []uuid.UUID
	snaps    []uuid.UUID // the policies Snapshot was called with
	evals    []string    // the snapshots Evaluate got
}

func (r *testRule) Name() string         { return r.name }
func (r *testRule) Feature() sdk.Feature { return sdk.FeatureApprovalChains }

func (r *testRule) Snapshot(_ context.Context, _ pgx.Tx, orgID, policyID uuid.UUID) (json.RawMessage, error) {
	r.mu.Lock()
	r.snaps = append(r.snaps, policyID)
	fn := r.snapshot
	r.mu.Unlock()
	if fn != nil {
		return fn(orgID, policyID)
	}
	return json.RawMessage(`{"v":1}`), nil
}

func (r *testRule) Evaluate(_ context.Context, a sdk.Approval, snap json.RawMessage, votes []sdk.Vote, _ time.Time) (sdk.Evaluation, error) {
	r.mu.Lock()
	r.evals = append(r.evals, string(snap))
	fn := r.evaluate
	r.mu.Unlock()
	if fn != nil {
		return fn(a, snap, votes)
	}
	return twoApprovals(a, votes, r.notify), nil
}

func (r *testRule) Eligible(_ context.Context, a sdk.Approval, _ json.RawMessage, user uuid.UUID) (bool, error) {
	r.mu.Lock()
	fn := r.eligible
	r.mu.Unlock()
	if fn != nil {
		return fn(a, user)
	}
	return true, nil
}

// set changes the rule under its lock.
func (r *testRule) set(fn func(r *testRule)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(r)
}

// evalCount is how many times Evaluate ran.
func (r *testRule) evalCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.evals)
}

// twoApprovals denies on a deny and approves on two approvals, else waits on a's step.
func twoApprovals(a sdk.Approval, votes []sdk.Vote, notify []uuid.UUID) sdk.Evaluation {
	approvals := 0
	for _, v := range votes {
		if v.Decision == sdk.VoteDeny {
			return sdk.Evaluation{Status: sdk.ApprovalDenied, Step: a.Step}
		}
		approvals++
	}
	if approvals >= 2 {
		return sdk.Evaluation{Status: sdk.ApprovalApproved, Step: a.Step}
	}
	return sdk.Evaluation{Status: sdk.ApprovalPending, Step: a.Step, Notify: notify}
}

// ruleEnv is a service with rule "fake" registered behind active and the
// manual policy "chain" on the fixture resource naming it.
type ruleEnv struct {
	svc    *access.Service
	pool   *pgxpool.Pool
	f      dbtest.Fixture
	q      *dbtest.Mails
	rule   *testRule
	active *atomic.Bool
	policy uuid.UUID
}

func newRuleEnv(t *testing.T) ruleEnv {
	t.Helper()
	svc, pool, f, q, _ := newTestService(t)
	e := ruleEnv{svc: svc, pool: pool, f: f, q: q, rule: &testRule{name: "fake", notify: []uuid.UUID{f.AdminID, f.OtherMemberID}},
		active: &atomic.Bool{}}
	e.active.Store(true)
	svc.AddRule(e.rule, whenSet(e.active))
	e.policy = e.ruledPolicy(t, "chain", "fake")
	return e
}

// ruledPolicy adds a manual policy name on the fixture resource for all users with rule.
func (e ruleEnv) ruledPolicy(t *testing.T, name, rule string) uuid.UUID {
	t.Helper()
	id := e.f.ApprovalPolicy(t, e.pool, name, access.ModeManual, onResource(e.f.ResourceID), allUsers, noOne)
	setPolicy(t, e.pool, id, "rule = '"+rule+"'")
	return id
}

// request creates a request of the member; err is CreateRequest's.
func (e ruleEnv) request() (access.Approval, error) {
	return e.svc.CreateRequest(bg, e.f.Principal(e.f.MemberID),
		access.CreateRequestInput{ResourceID: &e.f.ResourceID, Duration: time.Hour, Reason: "x"})
}

// pending creates a pending request of the member under the rule.
func (e ruleEnv) pending(t *testing.T) access.Approval {
	t.Helper()
	a, err := e.request()
	require.NoError(t, err)
	require.Equal(t, access.StatusPending, a.Status)
	return a
}

// row reads rule, step, decided_by and comment of approval id.
func (e ruleEnv) row(t *testing.T, id uuid.UUID) (rule *string, step int, decidedBy *uuid.UUID, comment string) {
	t.Helper()
	require.NoError(t, e.pool.QueryRow(bg, "SELECT rule, step, decided_by, comment FROM approval WHERE id = $1", id).
		Scan(&rule, &step, &decidedBy, &comment))
	return rule, step, decidedBy, comment
}

// onlyUsers is an Eligible that accepts ids.
func onlyUsers(ids ...uuid.UUID) func(sdk.Approval, uuid.UUID) (bool, error) {
	return func(_ sdk.Approval, user uuid.UUID) (bool, error) { return slices.Contains(ids, user), nil }
}
