package inventory_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
)

type sentEmail struct {
	to, template string
	data         map[string]string
}

// fakeEmails records queued emails; *notify.Queue is the real one.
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

// take returns the emails queued since the last call.
func (f *fakeEmails) take() []sentEmail {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.sent
	f.sent = nil
	return out
}

func userEmail(t *testing.T, e hostEnv, id uuid.UUID) string {
	t.Helper()
	var email string
	require.NoError(t, e.sys.QueryRow(context.Background(), "SELECT email FROM users WHERE id = $1", id).Scan(&email))
	return email
}

func TestNotifyExpiring(t *testing.T) {
	e := setupHosts(t)
	emails := &fakeEmails{}
	hosts := inventory.NewHosts(e.pool, e.svc, e.ca, e.creds, emails, "https://werbot.test")
	admin := dbtest.User(t, e.pool, e.org, "admin")
	e.member(t)
	_, request := dbtest.NewSupport(t, e.pool, dbtest.Tenant{ID: e.org, Name: "a"}) // an admin for a time, who gets no mail
	dbtest.GrantSupport(t, e.pool, request)
	b := dbtest.NewTenant(t, e.pool, "b")
	e.exec(t, "UPDATE ssh_host SET cert_expires_at = now() + interval '30 days' WHERE org_id = $1", b.ID) // else it is noticed too
	dbtest.Unchanged(t, e.pool, b.ID)
	expiresIn := func(id uuid.UUID, d string) {
		e.exec(t, "UPDATE ssh_host SET cert_expires_at = now() + $2::interval WHERE id = $1", id, d)
	}
	web1, _ := e.enrolledHost(t, "web-1")
	expiresIn(web1, "6 days 12 hours")
	late, _ := e.enrolledHost(t, "web-2")
	expiresIn(late, "8 days")
	revoked, _ := e.enrolledHost(t, "web-3")
	expiresIn(revoked, "6 days 12 hours")
	require.NoError(t, e.hosts.Revoke(e.ctx, e.ownerP(), revoked))
	expired, _ := e.enrolledHost(t, "web-4")
	expiresIn(expired, "-1 hour")

	n, err := hosts.NotifyExpiring(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	want := map[string]string{"url": "https://werbot.test/resources/hosts", "hosts": "web-1.example", "expires_at": ""}
	var exp time.Time
	require.NoError(t, e.sys.QueryRow(context.Background(), "SELECT cert_expires_at FROM ssh_host WHERE id = $1", web1).Scan(&exp))
	want["expires_at"] = exp.UTC().Format(time.RFC3339)
	assert.ElementsMatch(t, []sentEmail{
		{userEmail(t, e, e.owner), "host_cert_expiring", want},
		{userEmail(t, e, admin), "host_cert_expiring", want},
	}, emails.take(), "each owner and admin, no member")

	n, err = hosts.NotifyExpiring(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n, "one notice per certificate")
	assert.Empty(t, emails.take())

	expiresIn(web1, "6 days 13 hours")
	n, err = hosts.NotifyExpiring(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, n, "a renewed certificate inside the window gets its own notice")
	assert.Len(t, emails.take(), 2)
}

func TestNotifyExpiringPerOrg(t *testing.T) {
	e := setupHosts(t)
	emails := &fakeEmails{}
	hosts := inventory.NewHosts(e.pool, e.svc, e.ca, e.creds, emails, "https://werbot.test")
	a, _ := e.enrolledHost(t, "web-1")
	b, _ := e.enrolledHost(t, "web-2")
	e.exec(t, "UPDATE ssh_host SET hostname = 'b', cert_expires_at = now() + interval '3 days' WHERE id = $1", b)
	e.exec(t, "UPDATE ssh_host SET hostname = 'a', cert_expires_at = now() + interval '5 days' WHERE id = $1", a)
	other := e.otherOrg(t)
	_, raw, err := e.hosts.CreateJoinToken(e.ctx, other, "ci", nil, 0, 0)
	require.NoError(t, err)
	c, err := e.enroll(t, enrollIn(raw, hostKey(t), "web-1"))
	require.NoError(t, err)
	e.exec(t, "UPDATE ssh_host SET hostname = 'c', cert_expires_at = now() + interval '1 day' WHERE id = $1", c.HostID)

	e.exec(t, "UPDATE organization SET state = 'blocked'")
	n, err := hosts.NotifyExpiring(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n, "no mail tells of a blocked organization")
	assert.Empty(t, emails.take())
	e.exec(t, "UPDATE organization SET state = CASE id WHEN $1 THEN 'suspended' ELSE 'active' END", e.org)

	n, err = hosts.NotifyExpiring(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 3, n, "after the block, and suspended as before")
	got := map[string]string{}
	for _, m := range emails.take() {
		got[m.to] = m.data["hosts"]
	}
	assert.Equal(t, map[string]string{userEmail(t, e, e.owner): "b, a", userEmail(t, e, other.UserID): "c"}, got,
		"one email per organization, earliest first")
}

func TestHostCertExpiryJob(t *testing.T) {
	e := setupHosts(t)
	assert.Equal(t, "host_cert.expiry", inventory.HostCertExpiryArgs{}.Kind())
	assert.Equal(t, jobs.QueueMaintenance, inventory.HostCertExpiryArgs{}.InsertOpts().Queue)
	assert.Equal(t, river.PeriodicJobOpts{ID: "host_cert.expiry", RunOnStart: true}, inventory.HostExpiryJobOpts,
		"hourly runs from start: a restart or a leader change skips no notice (G6)")
	t0 := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	assert.Equal(t, t0.Add(time.Hour), inventory.HostExpirySchedule.Next(t0))

	workers := river.NewWorkers()
	c, err := jobs.NewClient(e.pool, workers, inventory.RegisterHostJobs(workers, e.hosts), nil)
	require.NoError(t, err)
	assert.True(t, c.PeriodicJobs().RemoveByID("host_cert.expiry"))
}
