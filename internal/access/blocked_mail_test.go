package access_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestBlockedMailsWait: nothing about the requests of a blocked organization is mailed. The
// mail to the approvers and the summary wait until it is active again, and a request still
// expires meanwhile, without its mail. B is mailed all the time.
func TestBlockedMailsWait(t *testing.T) {
	e := newMailEnv(t)
	b := dbtest.Seed(t, e.pool)
	b.ApprovalPolicy(t, e.pool, "prod", access.ModeManual, onResource(b.ResourceID), allUsers, noOne)
	made := e.asks(t, e.f.Principal(e.f.MemberID), 2)
	state := func(state string) {
		t.Helper()
		_, err := e.pool.Exec(bg, "UPDATE organization SET state = $2 WHERE id = $1", e.f.OrgID, state)
		require.NoError(t, err)
	}
	held := func() (n int) {
		require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM river_job WHERE kind LIKE 'approval.mail%' AND state = 'scheduled' AND scheduled_at > now()
			AND attempted_at IS NOT NULL AND args->>'org_id' = $1`, e.f.OrgID).Scan(&n))
		return n
	}
	ofB := func() []string { return append(e.q.To(requestMail), e.q.To("access_decision")...) }

	state("blocked")
	_, err := e.jobs.Insert(bg, access.SummaryMailArgs{Org: e.f.OrgID, RequesterID: e.f.MemberID, ApproverID: e.f.OwnerID, Until: time.Now().Add(-time.Second)}, nil)
	require.NoError(t, err)
	inB, err := e.svc.CreateRequest(bg, b.Principal(b.MemberID), access.CreateRequestInput{ResourceID: &b.ResourceID, Reason: "x"})
	require.NoError(t, err)
	e.starts(t, e.jobs)
	require.Eventually(t, func() bool { return held() == 3 && len(e.q.Of(requestMail)) > 0 }, 20*time.Second, 10*time.Millisecond, "the jobs of A wait, B is mailed")
	for _, id := range []uuid.UUID{made[0].ID, inB.ID} {
		age(t, e.pool, id)
	}
	n, err := e.svc.Expire(bg)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
	assert.Equal(t, access.StatusExpired, status(t, e.pool, made[0].ID))
	assert.Equal(t, []string{emailOf(t, e.pool, b.MemberID)}, e.q.To("access_decision"))
	assert.NotContains(t, ofB(), emailOf(t, e.pool, e.f.OwnerID))
	assert.Empty(t, e.q.Of(summaryMail))

	e.q.Reset()
	state("active")
	_, err = e.pool.Exec(bg, "UPDATE river_job SET scheduled_at = now(), state = 'available' WHERE kind LIKE 'approval.mail%' AND state = 'scheduled'")
	require.NoError(t, err)
	e.done(t, "approval.mail")
	e.done(t, "approval.mail_summary")
	assert.ElementsMatch(t, []string{emailOf(t, e.pool, e.f.OwnerID), emailOf(t, e.pool, e.f.AdminID)}, e.q.To(requestMail), "the request that still waits, once")
	assert.Equal(t, []string{emailOf(t, e.pool, e.f.OwnerID)}, e.q.To(summaryMail))
}
