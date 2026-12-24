package app

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/notify"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess"
)

// supportWired are the services of the server and the customer a, with one owner.
type supportWired struct {
	*services
	pool, sys *pgxpool.Pool
	a         dbtest.Tenant
}

// deadMailServer does not answer.
func deadMailServer(t *testing.T) config.SMTP {
	t.Helper()
	host, port := hostPort(t, freeAddr(t))
	return config.SMTP{Host: host, Port: int(port), From: "werbot@example.test"}
}

func newSupportWired(t *testing.T, smtp config.SMTP) supportWired {
	t.Helper()
	pool, _ := dbtest.New(t)
	cfg := config.Config{DataDir: t.TempDir(), SecretKey: bytes.Repeat([]byte{1}, 32), WebURL: "https://w.example.test", SMTP: smtp}
	o, log := testServeOpts(t, cfg, pool), slog.New(slog.DiscardHandler)
	svc, err := newServices(t.Context(), cfg, pool, o.Box, o.CA, o.Signer, metrics.NewRegistry(), log)
	require.NoError(t, err)
	t.Cleanup(svc.Keys.Close)
	require.NoError(t, svc.newJobs(pool, log))
	return supportWired{svc, pool, dbtest.SystemPool(t, pool), dbtest.NewTenant(t, pool, "a")}
}

// request is a new request to a by somebody who may ask for it.
func (s supportWired) request(t *testing.T, emergency bool) supportaccess.Request {
	t.Helper()
	r, err := s.ask(t, emergency)
	require.NoError(t, err)
	return r
}

func (s supportWired) ask(t *testing.T, emergency bool) (r supportaccess.Request, err error) {
	t.Helper()
	user := dbtest.User(t, s.pool, dbtest.Org(t, s.pool), principal.RoleMember)
	s.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", user)
	s.exec(t, "INSERT INTO totp_secret (user_id, ciphertext, key_id, confirmed_at) VALUES ($1, 'x', 'x', now())", user)
	err = dbx.System(t.Context(), s.pool, dbx.ReasonSupport, func(tx pgx.Tx) (err error) {
		r, err = s.Support.Create(t.Context(), tx, supportaccess.NewRequest{OrgID: s.a.ID, RequestedBy: user, Reason: "A session does not start",
			Role: principal.RoleMember, Duration: 30 * time.Minute, Emergency: emergency})
		return err
	})
	return r, err
}

func (s supportWired) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	tag, err := s.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected(), sql)
}

// told are the events of the request id in the journal of the customer and in that of
// the installation whose action ends in verb.
func (s supportWired) told(t *testing.T, id uuid.UUID, verb string) (n [2]int) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE org_id = $1 AND action = 'support_access.' || $3),
		count(*) FILTER (WHERE org_id IS NULL AND action = 'instance.support_access.' || $3) FROM audit_event WHERE target_id = $2::text`,
		s.a.ID, id, verb).Scan(&n[0], &n[1]))
	return n
}

// TestSupportNeedsMail: a server without mail starts no emergency access, as nobody
// would hear of it.
func TestSupportNeedsMail(t *testing.T) {
	s := newSupportWired(t, config.SMTP{})
	_, err := s.ask(t, true)
	require.ErrorIs(t, err, supportaccess.ErrNoMailDelivery)
}

// TestSupportMailLinks: the links in the emails of the server lead to its address.
func TestSupportMailLinks(t *testing.T) {
	s := newSupportWired(t, deadMailServer(t))
	r := s.request(t, true)
	var raw []byte
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT args FROM river_job WHERE args->>'ref' = $1", r.ID.String()).Scan(&raw))
	var args notify.SendEmailArgs
	require.NoError(t, json.Unmarshal(raw, &args))
	data, err := s.Box.Open(args.SealedData, args.KeyID)
	require.NoError(t, err)
	assert.Contains(t, string(data), "https://w.example.test/")
}

// TestSupportMailGivenUp: the jobs of the server record the email about a request that
// could not be sent, once in the request and once in each journal: one whose last
// attempt fails now, and one that River has given up without the worker.
func TestSupportMailGivenUp(t *testing.T) {
	s := newSupportWired(t, deadMailServer(t))
	failing, lost, waits := s.request(t, true), s.request(t, false), s.request(t, false)
	const job = "UPDATE river_job SET "
	s.exec(t, job+"attempt = 4 WHERE args->>'ref' = $1", failing.ID.String())
	s.exec(t, job+"state = 'discarded', finalized_at = now() WHERE args->>'ref' = $1", lost.ID.String())
	s.exec(t, job+"state = 'scheduled', scheduled_at = now() + interval '1 hour' WHERE args->>'ref' = $1", waits.ID.String())
	marked := func(id uuid.UUID) (yes bool) {
		require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT mail_failed_at IS NOT NULL FROM support_access_request WHERE id = $1", id).Scan(&yes))
		return yes
	}
	require.False(t, marked(failing.ID) || marked(lost.ID), "control")

	require.NoError(t, s.Jobs.Start(context.Background()))
	t.Cleanup(func() { _ = s.Jobs.Stop(context.Background()) })
	require.Eventually(t, func() bool { return marked(failing.ID) && marked(lost.ID) }, 30*time.Second, 20*time.Millisecond)
	assert.False(t, marked(waits.ID))
	for id, want := range map[uuid.UUID][2]int{failing.ID: {1, 1}, lost.ID: {1, 1}, waits.ID: {}} {
		assert.Equal(t, want, s.told(t, id, "notify_failed"))
	}
	var status string
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT status FROM support_access_request WHERE id = $1", failing.ID).Scan(&status))
	assert.Equal(t, "active", status, "the access goes on")
}

// TestSupportAccountDeletedWired: the services of the server end the access of an
// account before they delete it.
func TestSupportAccountDeletedWired(t *testing.T) {
	s := newSupportWired(t, deadMailServer(t))
	r, other := s.request(t, true), s.request(t, false)
	var email string
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT email FROM users WHERE id = $1", r.RequestedBy).Scan(&email))
	s.exec(t, "UPDATE users SET password_hash = 'x' WHERE id = $1", other.RequestedBy) // an instance admin who can sign in remains
	require.NoError(t, dbx.System(t.Context(), s.pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
		_, err := s.Identity.DeleteUser(t.Context(), tx, email)
		return err
	}))
	assert.Equal(t, [2]int{1, 0}, s.told(t, r.ID, "end"))
	assert.Zero(t, s.told(t, other.ID, "end"))
}
