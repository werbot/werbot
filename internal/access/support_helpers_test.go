package access_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// supportEnv is channelEnv with a temporary member of support in the role admin,
// the kind slack, the rule open, under which everybody may vote and two approvals
// decide, and a second organization, which stays as it is.
type supportEnv struct {
	channelEnv
	app     *pgxpool.Pool
	q       *dbtest.Mails
	set     *fakeSettings
	rule    *testRule
	support uuid.UUID
}

func newSupportEnv(t *testing.T) supportEnv {
	t.Helper()
	app, pool, f, q, set := newTestBase(t)
	pol := f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	e := supportEnv{channelEnv: channelEnv{nil, pool, f, &fakeChannels{}, pol}, app: app, q: q, set: set, rule: &testRule{name: "open"}}
	e.svc = e.newService(app)
	e.support = e.newSupport(t)
	dbtest.Unchanged(t, pool, dbtest.NewFullTenant(t, pool, "b").ID)
	return e
}

// newService is the service of the environment on app.
func (e supportEnv) newService(app *pgxpool.Pool) *access.Service {
	svc := access.New(app, e.q, e.set, access.Config{WebURL: "https://werbot.test", Channels: e.ch, EvalCondition: fakeEval,
		Plans: &fakePlans{query: map[uuid.UUID]bool{}, hidden: map[uuid.UUID]bool{}}})
	svc.AddChannelKind("slack")
	svc.AddRule(e.rule, always)
	return svc
}

// newSupport is a new person of support with an access that has started.
func (e supportEnv) newSupport(t *testing.T) uuid.UUID {
	t.Helper()
	user, request := dbtest.NewSupport(t, e.pool, dbtest.Tenant{ID: e.f.OrgID, Name: "A"})
	dbtest.GrantSupport(t, e.pool, request)
	return user
}

// as is the principal of user, support in its role admin.
func (e supportEnv) as(user uuid.UUID) principal.Principal {
	p := e.f.Principal(user)
	if user == e.support {
		p.Role = principal.RoleAdmin
	}
	return p
}

// expire ends the access of support in time only: the row stays.
func (e supportEnv) expire(t *testing.T) {
	t.Helper()
	_, err := e.pool.Exec(bg, "UPDATE membership SET created_at = now() - interval '1 hour', expires_at = now() - interval '1 second' WHERE user_id = $1", e.support)
	require.NoError(t, err)
}

// end closes the access of support, as its job and a revocation do.
func (e supportEnv) end(t *testing.T) {
	t.Helper()
	require.NoError(t, e.endNow())
}

// endNow is end with its error, for a goroutine.
func (e supportEnv) endNow() error {
	return dbx.System(bg, e.pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
		if _, err := tx.Exec(bg, "DELETE FROM membership WHERE user_id = $1", e.support); err != nil {
			return err
		}
		_, err := tx.Exec(bg, "UPDATE support_access_request SET status = 'ended' WHERE requested_by = $1", e.support)
		return err
	})
}

// again starts a new access of support, whose earlier one has ended.
func (e supportEnv) again(t *testing.T) {
	t.Helper()
	var ended uuid.UUID
	require.NoError(t, e.pool.QueryRow(bg, "SELECT id FROM support_access_request WHERE requested_by = $1", e.support).Scan(&ended))
	dbtest.GrantSupport(t, e.pool, dbtest.AskSupport(t, e.pool, ended))
}

// ruled puts the policy under the rule open.
func (e supportEnv) ruled(t *testing.T) { setPolicy(t, e.pool, e.policy, "rule = 'open'") }

// approvers names who decides in the policy.
func (e supportEnv) approvers(t *testing.T, kind string, ids ...uuid.UUID) {
	t.Helper()
	list, err := json.Marshal(map[string][]uuid.UUID{kind: ids})
	require.NoError(t, err)
	setPolicy(t, e.pool, e.policy, "approvers = '"+string(list)+"'")
}

// addVote casts v on approval id as a module does in its transaction.
func (e supportEnv) addVote(id uuid.UUID, v sdk.Vote) error {
	return inOrg(e.pool, e.f.OrgID, func(tx pgx.Tx) error { return e.svc.Approvals().AddVote(bg, tx, id, v) })
}

// access is a pending access request of user.
func (e supportEnv) access(t *testing.T, user uuid.UUID) access.Approval {
	t.Helper()
	a, err := e.svc.CreateRequest(bg, e.as(user), access.CreateRequestInput{ResourceID: &e.f.ResourceID, Duration: time.Hour, Reason: "x"})
	require.NoError(t, err)
	require.Equal(t, access.StatusPending, a.Status)
	return a
}

// command is a pending command of the member.
func (e supportEnv) command(t *testing.T) access.Approval {
	t.Helper()
	a, err := e.svc.RequestCommandApproval(bg, commandInput(e.f))
	require.NoError(t, err)
	return a
}
