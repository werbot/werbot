package app

import (
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk"
)

// TestIdleJobsRegistered: the server works both jobs, one of them for an organization, and
// runs orglife.idle by itself.
func TestIdleJobsRegistered(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	kinds := registeredKinds(t, s.d.workers)
	assert.Contains(t, kinds, "orglife.idle")
	assert.Contains(t, kinds, "orglife.idle_notice")
	assert.True(t, tenancy.SystemJobs[orglife.IdleArgs{}.Kind()])
	assert.False(t, tenancy.SystemJobs[orglife.IdleNoticeArgs{}.Kind()])
	var ids []string
	for _, p := range s.d.periodic {
		ids = append(ids, reflect.ValueOf(p).Elem().FieldByName("opts").Elem().FieldByName("ID").String())
	}
	assert.Contains(t, ids, "orglife.idle")
}

// idleOrgOf makes an organization that nobody has used for 100 days, with its owner.
func idleOrgOf(t *testing.T, pool *pgxpool.Pool, plans *planSource) (org, owner uuid.UUID) {
	t.Helper()
	org = dbtest.Org(t, pool)
	owner = dbtest.User(t, pool, org, principal.RoleOwner)
	_, err := dbtest.SystemPool(t, pool).Exec(t.Context(), "UPDATE organization SET created_at = now() - interval '100 days' WHERE id = $1", org)
	require.NoError(t, err)
	plans.set(org, sdk.Plan{State: sdk.PlanFree})
	return org, owner
}

// TestIdleHeldServer: a held server, on a copy of the database or with WERBOT_OUTBOUND=off,
// works neither of the two jobs that wait: no email, no event, no deletion. The usual server
// on the same database then does both, through its mail server.
func TestIdleHeldServer(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	dbtest.Seed(t, pool) // in use
	storeLicense(t, pool, []string{string(sdk.FeatureCloud)}, time.Now().AddDate(1, 0, 0))
	confirmFor(t, sys, "localhost:8080")
	plans := newPlanSource()
	due, warned := idleOrgOf(t, pool, plans)
	fresh, owner := idleOrgOf(t, pool, plans)
	_, err := sys.Exec(t.Context(), `WITH p AS (SELECT werbot_month_partitions('audit_event', now() - interval '20 days', now()))
		SELECT count(*) FROM p`)
	require.NoError(t, err)
	_, err = sys.Exec(t.Context(), `INSERT INTO audit_event (org_id, actor_kind, action, target_type, target_id, data, created_at) VALUES
		($1, 'system', 'organization.idle_notice', 'organization', '', jsonb_build_object('user_id', $2::uuid), now() - interval '16 days'),
		(NULL, 'system', 'instance.idle_count', 'installation', '', '{}', now() - interval '2 days')`, due, warned)
	require.NoError(t, err)
	insertJob(t, pool, orglife.IdleArgs{})
	insertJob(t, pool, orglife.IdleNoticeArgs{Org: fresh, User: owner})
	copied, copyURL := dbtest.Copy(t, pool)

	box, smtp := startMailbox(t)
	start := func(url, outbound string) markedServer {
		s := markedServer{log: &syncBuffer{}, metrics: freeAddr(t)}
		vars := markedEnv(t, url, testPublicURL)
		for k, v := range smtp {
			vars[k] = v
		}
		vars["WERBOT_METRICS_ADDR"], vars["WERBOT_OUTBOUND"] = s.metrics, outbound
		s.replica = startRunLogged(t, []string{"server"}, env(vars), Options{LicenseKeys: testLicenseKeys, OrgPlans: plans}, s.log).healthy(t)
		return s
	}
	done := func(on *pgxpool.Pool) [4]int {
		return [4]int{countRows(t, on, "SELECT count(*) FROM organization WHERE id = $1 AND state = 'pending_deletion'", due),
			countRows(t, on, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'organization.idle_notice'", fresh),
			countRows(t, on, "SELECT count(*) FROM river_job WHERE kind LIKE 'orglife.idle%' AND (state <> 'available' OR attempt > 0)"),
			len(box.with("Free plan"))}
	}
	copyHeld, off := start(copyURL, ""), start(dbURL, "off")
	copyHeld.requireStopped(t)
	off.requireStopped(t)
	time.Sleep(heldWait)
	assert.Equal(t, [4]int{}, done(dbtest.SystemPool(t, copied)), "a copy")
	assert.Equal(t, [4]int{}, done(sys), "WERBOT_OUTBOUND=off")
	copyHeld.stop()
	off.stop()

	start(dbURL, "").requireActs(t)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		got := done(sys)
		assert.Equal(c, [2]int{1, 1}, [2]int{got[0], got[1]})
		assert.Equal(c, 2, got[3], "the letter to one owner, the email about the deletion to the other")
	}, 20*time.Second, 100*time.Millisecond)
	stays := done(dbtest.SystemPool(t, copied))
	assert.Equal(t, []int{0, 0, 0}, stays[:3], "the copy stays as it is")
}
