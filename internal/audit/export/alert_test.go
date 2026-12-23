package export

import (
	"context"
	"net/http/httptest"
	"regexp"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

type sentEmail struct {
	to, template string
	data         map[string]string
}

// fakeEmails records queued emails; notify.Queue is the real one.
type fakeEmails struct {
	mu   sync.Mutex
	sent []sentEmail
}

func (f *fakeEmails) EnqueueTx(_ context.Context, _ pgx.Tx, to, template string, data map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sentEmail{to, template, data})
	return nil
}

func (f *fakeEmails) take() []sentEmail {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.sent
	f.sent = nil
	return out
}

func (e *runEnv) email(t *testing.T, user uuid.UUID) string {
	t.Helper()
	var s string
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT email FROM users WHERE id = $1", user).Scan(&s))
	return s
}

func (e *runEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := e.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

// TestScheduleAlertsAfterHour: a sink failing for over an hour mails each
// owner and admin once per failing episode.
func TestScheduleAlertsAfterHour(t *testing.T) {
	e, client := scheduleEnv(t)
	emails := &fakeEmails{}
	e.deps.Emails = emails
	owner := dbtest.User(t, e.pool, e.org, "owner")
	admin := dbtest.User(t, e.pool, e.org, "admin")
	dbtest.User(t, e.pool, e.org, "member")
	_, request := dbtest.NewSupport(t, e.pool, dbtest.Tenant{ID: e.org, Name: "a"}) // an admin for a time, who gets no mail
	dbtest.GrantSupport(t, e.pool, request)
	b := dbtest.NewTenant(t, e.pool, "b")
	e.exec(t, "UPDATE audit_sink SET enabled = false WHERE id = $1", b.AuditSink) // else it exports
	dbtest.Unchanged(t, e.pool, b.ID)
	h := newHook(t)
	failing := e.webhookSink(t, h, "native")
	recent := e.webhookSink(t, h, "native")
	off := e.webhookSink(t, h, "native")
	e.exec(t, "UPDATE audit_sink SET last_error = 'webhook: status 500 <b>', failing_since = now() - interval '61 minutes' WHERE id = ANY($1)",
		[]uuid.UUID{failing, off})
	e.exec(t, "UPDATE audit_sink SET enabled = false WHERE id = $1", off)
	e.exec(t, "UPDATE audit_sink SET last_error = 'x', failing_since = now() - interval '59 minutes' WHERE id = $1", recent)

	require.NoError(t, schedule(t.Context(), e.deps, client))
	s := e.state(t, failing)
	require.NotNil(t, s.AlertedAt)
	var name string
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT name FROM audit_sink WHERE id = $1", failing).Scan(&name))
	want := map[string]string{"url": "https://werbot.test/settings/audit-export", "sink": name,
		"since": s.FailingSince.UTC().Format(time.RFC3339), "error": "webhook: status 500 <b>"}
	assert.ElementsMatch(t, []sentEmail{
		{e.email(t, owner), "audit_sink_failing", want},
		{e.email(t, admin), "audit_sink_failing", want},
	}, emails.take(), "owner and admin only, not the member; the recent and the disabled sink none")
	assert.Nil(t, e.state(t, recent).AlertedAt)

	require.NoError(t, schedule(t.Context(), e.deps, client))
	assert.Empty(t, emails.take(), "one email per failing episode")
}

func TestScheduleLagMetric(t *testing.T) {
	e, client := scheduleEnv(t)
	e.deps.Emails = &fakeEmails{}
	h := newHook(t)
	sink := e.webhookSink(t, h, "native")
	e.exec(t, "UPDATE audit_sink SET last_success_at = now() - interval '90 seconds' WHERE id = $1", sink)

	require.NoError(t, schedule(t.Context(), e.deps, client))
	rec := httptest.NewRecorder()
	e.deps.Metrics.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	m := regexp.MustCompile(`werbot_audit_sink_lag_seconds\{sink="` + sink.String() + `"\} (\d+)`).FindStringSubmatch(rec.Body.String())
	require.NotNil(t, m, rec.Body.String())
	lag, err := strconv.Atoi(m[1])
	require.NoError(t, err)
	assert.GreaterOrEqual(t, lag, 90)
	assert.Less(t, lag, 120)
}
