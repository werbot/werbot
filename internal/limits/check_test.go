package limits

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// noon is the time of the checks: the rows dbtest writes are long before it.
var noon = time.Date(2040, 3, 14, 12, 0, 0, 0, time.UTC)

// active marks subject active in orgID some days before noon.
func (e *env) active(t *testing.T, orgID uuid.UUID, kind string, subject uuid.UUID, daysAgo int) {
	t.Helper()
	e.exec(t, "INSERT INTO usage_daily (org_id, day, kind, subject_id) VALUES ($1, $2, $3, $4)", orgID, noon.AddDate(0, 0, -daysAgo), kind, subject)
}

// member adds a member of orgID that joined at joined.
func (e *env) member(t *testing.T, orgID uuid.UUID, joined time.Time) uuid.UUID {
	t.Helper()
	id := dbtest.User(t, e.pool, orgID, "member")
	e.exec(t, "UPDATE membership SET created_at = $2 WHERE user_id = $1", id, joined)
	return id
}

// agent adds an agent of tn created at created.
func (e *env) agent(t *testing.T, tn dbtest.Tenant, created time.Time) uuid.UUID {
	t.Helper()
	id := dbtest.Agent(t, e.pool, tn.ID, tn.Member, "x"+strings.ReplaceAll(uuid.NewString(), "-", ""))
	e.exec(t, "UPDATE agent SET created_at = $2 WHERE id = $1", id, created)
	return id
}

// check checks l for subject at noon in a transaction of orgID.
func (e *env) check(t *testing.T, orgID uuid.UUID, l sdk.Limit, subject uuid.UUID) error {
	t.Helper()
	return e.checkAt(t, noon, orgID, l, subject)
}

func (e *env) checkAt(t *testing.T, now time.Time, orgID uuid.UUID, l sdk.Limit, subject uuid.UUID) error {
	t.Helper()
	org := e.svc.For(t.Context(), orgID)
	return e.inOrg(t, orgID, func(tx pgx.Tx) error { return org.check(t.Context(), tx, now, l, subject) })
}

func assertReached(t *testing.T, err error, l sdk.Limit) {
	t.Helper()
	require.ErrorIs(t, err, sdk.ErrLimitReached)
	text := "plan limit reached: " + string(l)
	if l == sdk.LimitChildOrganizations {
		text += ": this limit ends after the first payment, which can take up to a day to arrive"
	}
	assert.EqualError(t, err, text)
}

// testActive: with 5 allowed the fifth passes and the sixth does not, unless
// it is active already. Days count from 29 days ago.
func testActive(t *testing.T, kind string, l sdk.Limit) {
	e := newEnv(t)
	e.limit(e.a.ID, l, 5)
	e.limit(e.b.ID, l, 5)
	first := uuid.New()
	e.active(t, e.a.ID, kind, first, 0)
	e.active(t, e.a.ID, kind, first, 3) // one subject on two days
	for _, daysAgo := range []int{1, 15, 29} {
		e.active(t, e.a.ID, kind, uuid.New(), daysAgo)
	}
	old := uuid.New()
	e.active(t, e.a.ID, kind, old, 30)
	for range 4 {
		e.active(t, e.b.ID, kind, uuid.New(), 1)
	}
	e.active(t, e.a.ID, map[string]string{"human": "agent", "agent": "human"}[kind], uuid.New(), 1)
	require.NoError(t, e.check(t, e.a.ID, l, uuid.Nil), "4 places taken")

	e.active(t, e.a.ID, kind, uuid.New(), 2)
	assertReached(t, e.check(t, e.a.ID, l, uuid.Nil), l)
	assertReached(t, e.check(t, e.a.ID, l, uuid.New()), l)
	assertReached(t, e.check(t, e.a.ID, l, old), l)
	require.NoError(t, e.check(t, e.a.ID, l, first), "active already")
	require.NoError(t, e.check(t, e.b.ID, l, uuid.Nil), "B has a place left")
	assertReached(t, e.check(t, e.a.ID, l, uuid.Nil), l)
	e.active(t, e.b.ID, kind, uuid.New(), 2)
	assertReached(t, e.check(t, e.b.ID, l, first), l) // active only in A
}

func TestCheckActiveHumans(t *testing.T) { testActive(t, "human", sdk.LimitActiveHumans) }

func TestCheckActiveAgents(t *testing.T) { testActive(t, "agent", sdk.LimitActiveAgents) }

// TestCheckWindowUTC: the window ends on the UTC day, whatever the zone of
// the clock.
func TestCheckWindowUTC(t *testing.T) {
	e := newEnv(t)
	const l = sdk.LimitActiveHumans
	e.limit(e.a.ID, l, 1)
	now := noon.Add(10 * time.Hour).In(time.FixedZone("", 3*60*60)) // already the next day there
	e.active(t, e.a.ID, "human", uuid.New(), 30)
	require.NoError(t, e.checkAt(t, now, e.a.ID, l, uuid.Nil))
	e.active(t, e.a.ID, "human", uuid.New(), 29)
	assertReached(t, e.checkAt(t, now, e.a.ID, l, uuid.Nil), l)
}

// TestCheckCountsNewMembers: who joined in the window takes a place before
// the first event; who joined earlier or is disabled does not.
func TestCheckCountsNewMembers(t *testing.T) {
	e := newEnv(t)
	const l = sdk.LimitActiveHumans
	e.limit(e.a.ID, l, 5)
	e.limit(e.b.ID, l, 5)
	e.active(t, e.a.ID, "human", uuid.New(), 1)
	e.active(t, e.a.ID, "human", uuid.New(), 1)
	both := e.member(t, e.a.ID, noon.Add(-day)) // active and new: one place
	e.active(t, e.a.ID, "human", both, 0)
	e.member(t, e.a.ID, noon.Add(-31*day))
	disabled := e.member(t, e.a.ID, noon.Add(-day))
	e.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'admin' WHERE user_id = $1", disabled)
	e.member(t, e.a.ID, noon.Add(-30*day))
	require.NoError(t, e.check(t, e.a.ID, l, uuid.Nil), "4 places taken")

	idle := e.member(t, e.a.ID, noon.Add(-time.Hour))
	assertReached(t, e.check(t, e.a.ID, l, uuid.Nil), l)
	assertReached(t, e.check(t, e.a.ID, l, idle), l) // new, not active
	require.NoError(t, e.check(t, e.b.ID, l, uuid.Nil))
}

// TestCheckCountsNewAgents: agents created in the window take a place before
// their first run; an older unused and a frozen one do not.
func TestCheckCountsNewAgents(t *testing.T) {
	e := newEnv(t)
	const l = sdk.LimitActiveAgents
	e.limit(e.a.ID, l, 5)
	e.limit(e.b.ID, l, 5)
	for range 3 {
		e.agent(t, e.a, noon.Add(-day))
	}
	both := e.agent(t, e.a, noon.Add(-day)) // active and new: one place
	e.active(t, e.a.ID, "agent", both, 0)
	e.agent(t, e.a, noon.Add(-31*day))
	frozen := e.agent(t, e.a, noon.Add(-day))
	e.exec(t, "UPDATE agent SET status = 'frozen' WHERE id = $1", frozen)
	require.NoError(t, e.check(t, e.a.ID, l, uuid.Nil), "4 places taken")

	idle := e.agent(t, e.a, noon.Add(-30*day))
	assertReached(t, e.check(t, e.a.ID, l, uuid.Nil), l)
	assertReached(t, e.check(t, e.a.ID, l, idle), l) // new, not active
	require.NoError(t, e.check(t, e.a.ID, l, both))
	require.NoError(t, e.check(t, e.b.ID, l, uuid.Nil))
}

func TestCheckGatewayPools(t *testing.T) {
	e := newEnv(t) // one pool each
	const l = sdk.LimitGatewayPools
	e.limit(e.a.ID, l, 2)
	e.limit(e.b.ID, l, 2)
	require.NoError(t, e.check(t, e.a.ID, l, uuid.Nil))
	dbtest.Gateway(t, e.pool, e.a.ID, "local")
	assertReached(t, e.check(t, e.a.ID, l, uuid.Nil), l)
	require.NoError(t, e.check(t, e.b.ID, l, uuid.Nil))
}

// TestCheckRelayConnections: only open sessions through the relay count.
func TestCheckRelayConnections(t *testing.T) {
	e := newEnv(t)
	const l = sdk.LimitRelayConnections
	e.limit(e.a.ID, l, 10)
	e.limit(e.b.ID, l, 10)
	session := func(tn dbtest.Tenant, transport string) (id uuid.UUID) {
		t.Helper()
		require.NoError(t, e.sys.QueryRow(t.Context(), `INSERT INTO session (org_id, user_id, resource_id, gateway_id, gateway_instance_id, client_ip, kind, transport)
			VALUES ($1, $2, $3, $4, $5, '10.0.0.1', 'terminal', $6) RETURNING id`,
			tn.ID, tn.Member, tn.Resource, tn.Pool, tn.Instance, transport).Scan(&id))
		return id
	}
	for range 9 {
		session(e.a, "relay")
	}
	session(e.a, "tcp")
	session(e.a, "ws")
	session(e.b, "relay")
	require.NoError(t, e.check(t, e.a.ID, l, uuid.Nil))
	last := session(e.a, "relay")
	assertReached(t, e.check(t, e.a.ID, l, uuid.Nil), l)
	require.NoError(t, e.check(t, e.b.ID, l, uuid.Nil))
	e.exec(t, "UPDATE session SET ended_at = now(), end_reason = 'client' WHERE id = $1", last)
	require.NoError(t, e.check(t, e.a.ID, l, uuid.Nil))
}

// TestCheckZeroAndNegative: 0 and a negative value allow none.
func TestCheckZeroAndNegative(t *testing.T) {
	e := newEnv(t)
	const l = sdk.LimitGatewayPools
	c := dbtest.Org(t, e.pool) // no pool
	e.limit(c, l, 1)
	require.NoError(t, e.check(t, c, l, uuid.Nil))
	for _, value := range []int64{0, -1} {
		e.limit(c, l, value)
		assertReached(t, e.check(t, c, l, uuid.Nil), l)
	}
}

// TestCheckPlanUnknownSkips: without any known plan no limit applies.
func TestCheckPlanUnknownSkips(t *testing.T) {
	e := newEnv(t)
	const l = sdk.LimitGatewayPools
	e.own(t, e.a.ID, l, new(int64(1)))
	e.limit(e.a.ID, l, 1)
	assertReached(t, e.check(t, e.a.ID, l, uuid.Nil), l)
	e.src.fail(errSource)
	e.svc.plans.InvalidateAll()
	assertReached(t, e.check(t, e.a.ID, l, uuid.Nil), l) // the last known plan
	plans, _ := newPlans(t, e.src)
	e.svc = New(plans)
	require.NoError(t, e.check(t, e.a.ID, l, uuid.Nil))
}

// TestCheckNothingCounted: a limit that counts nothing needs no query.
func TestCheckNothingCounted(t *testing.T) {
	e := newEnv(t)
	for _, l := range []sdk.Limit{sdk.LimitAuditRetentionDays, sdk.LimitRecordingRetentionDays, sdk.LimitAPIRate, sdk.LimitStatementTimeoutMS, "other"} {
		e.limit(e.a.ID, l, 0)
		require.NoError(t, e.svc.For(t.Context(), e.a.ID).Check(t.Context(), nil, l), l)
	}
}

func TestCheckNilService(t *testing.T) {
	var s *Service
	for desc, org := range map[string]Org{"nil service": s.For(t.Context(), uuid.New()), "zero": {}} {
		require.NoError(t, org.Check(t.Context(), nil, sdk.LimitActiveHumans), desc)
		keep, err := org.Retention(t.Context(), nil, sdk.LimitAuditRetentionDays, day)
		require.NoError(t, err, desc)
		assert.Equal(t, day, keep, desc)
	}
}

// TestCheckAsSystem: a system transaction, which sees every organization,
// counts and limits only the one asked for.
func TestCheckAsSystem(t *testing.T) {
	e := newEnv(t)
	limits := []sdk.Limit{sdk.LimitActiveHumans, sdk.LimitActiveAgents, sdk.LimitGatewayPools, sdk.LimitRelayConnections}
	const n = 3 // B has more of everything, and an org_limit of 0
	allowed := map[sdk.Limit]int64{}
	for _, l := range limits {
		allowed[l] = n
		e.own(t, e.b.ID, l, new(int64(0)))
	}
	e.src.set(e.a.ID, sdk.Plan{Limits: allowed})
	for range n {
		e.member(t, e.b.ID, noon)
		e.agent(t, e.b, noon)
		e.active(t, e.b.ID, "human", uuid.New(), 1)
		e.active(t, e.b.ID, "agent", uuid.New(), 1)
		dbtest.Gateway(t, e.pool, e.b.ID, uuid.NewString())
		e.exec(t, "INSERT INTO session (org_id, client_ip, kind, transport) VALUES ($1, '10.0.0.1', 'terminal', 'relay')", e.b.ID)
	}
	for _, l := range limits {
		check := func(orgID uuid.UUID) error {
			org := e.svc.For(t.Context(), orgID)
			return dbx.System(t.Context(), e.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
				return org.check(t.Context(), tx, noon, l, uuid.Nil)
			})
		}
		require.NoError(t, check(e.a.ID), l)
		assertReached(t, check(e.b.ID), l)
	}
}
