package app

import (
	"context"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestE2ERequestMails: 300 requests of one person to 10 approvers are at most 100 emails in
// MailWindow: 5 for each of them at once and 5 summaries, through a mail server that takes a
// while for each. A password reset that comes in
// the middle of them does not wait for those that are queued.
func TestE2ERequestMails(t *testing.T) {
	const approvers, summaries = 10, int(access.MailWindow / access.SummaryEvery)
	if left := time.Until(time.Now().Truncate(access.SummaryEvery).Add(access.SummaryEvery)); left < time.Minute {
		time.Sleep(left) // no summary becomes due but by the test
	}
	mail, vars := startMailbox(t)
	mail.slow = 500 * time.Millisecond
	s, _ := startStackEnv(t, func(string) map[string]string { return vars })
	dbtest.OneRateWindow(t, s.pool)
	org := s.orgID(t)
	for range approvers - 1 { // and alice
		dbtest.User(t, s.pool, org, principal.RoleAdmin)
	}
	srv := s.addResource(t, "srv", "ssh")
	requestPolicy(t, signIn(t, s.url, "alice@example.com"), "srv-access", false, srv)
	_, bob, _ := s.addMember(t, "bob")
	jobsLeft := func(kinds ...string) (n int) {
		require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT count(*) FROM river_job WHERE kind = ANY($1) AND state <> 'completed'", kinds).Scan(&n))
		return n
	}
	got := func() (n int) {
		for _, text := range []string{"bob requests access", "Requests of bob"} {
			for _, mails := range mail.with(text) {
				n += len(mails)
			}
		}
		return n
	}

	summariesDue := func() {
		require.Eventually(t, func() bool { return jobsLeft("approval.mail") == 0 }, time.Minute, 50*time.Millisecond)
		require.Equal(t, approvers, jobsLeft("approval.mail_summary"), "one for each approver")
		_, err := s.sys.Exec(t.Context(), "UPDATE river_job SET scheduled_at = now(), state = 'available' WHERE kind = 'approval.mail_summary' AND state = 'scheduled'")
		require.NoError(t, err)
		require.Eventually(t, func() bool { return jobsLeft("approval.mail_summary") == 0 }, time.Minute, 50*time.Millisecond)
	}

	reset := make(chan time.Duration, 1)
	for i := range access.AsksPerMinute {
		_, err := bob.req.CreateRequest(t.Context(), connect.NewRequest(&werbotv1.CreateRequestRequest{ResourceId: srv.String(), Reason: "x"}))
		require.NoError(t, err)
		if (i+1)%(access.AsksPerMinute/summaries) == 0 {
			summariesDue()
		}
		if i != access.MailsAtOnce {
			continue
		}
		require.Eventually(t, func() bool { return jobsLeft("approval.mail") == 0 }, 20*time.Second, 10*time.Millisecond)
		go func() {
			start := time.Now()
			_, err := werbotv1connect.NewAuthServiceClient(http.DefaultClient, s.url).RequestPasswordReset(context.Background(),
				connect.NewRequest(&werbotv1.RequestPasswordResetRequest{Email: "bob@example.com"}))
			for err == nil && len(mail.with("/reset-password/")) == 0 {
				time.Sleep(10 * time.Millisecond)
			}
			reset <- time.Since(start)
		}()
	}
	took := <-reset
	t.Logf("the reset took %v, %d of the other emails were out at the end of the requests", took, got())
	assert.Less(t, took, 3*time.Second)

	require.Eventually(t, func() bool { return jobsLeft("send_email") == 0 }, time.Minute, 50*time.Millisecond)
	assert.Equal(t, approvers*(access.MailsAtOnce+summaries), got())
	assert.Len(t, mail.with("<strong>300</strong>"), approvers, "the last summary of each approver")
}
