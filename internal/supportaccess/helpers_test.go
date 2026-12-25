package supportaccess

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/notify"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

const reason = "A session does not start"

// stand is a service with the real identity service and the real email queue, the
// organization a with two enabled owners, and staff, an instance admin with a second
// factor and an own organization. The rows of b stay as they are.
type stand struct {
	pool, sys    *pgxpool.Pool
	svc          *Service
	ids          *identity.Service
	box          *secretbox.Box
	channels     *channels
	a, b         dbtest.Tenant
	second, home uuid.UUID // the second owner of a; the organization of staff
	staff        uuid.UUID
	name         string // of staff, as the organization reads it
}

// channels records the events of the channels.
type channels struct{ events []ChannelEvent }

func (c *channels) EnqueueTx(_ context.Context, _ pgx.Tx, ev ChannelEvent) error {
	c.events = append(c.events, ev)
	return nil
}

func newStand(t *testing.T) *stand {
	t.Helper()
	pool, _ := dbtest.New(t)
	box, err := secretbox.New(bytes.Repeat([]byte{1}, 32), nil)
	require.NoError(t, err)
	workers := river.NewWorkers()
	river.AddWorker(workers, notify.NewWorker(nil, box)) // only registers the kind for InsertTx
	client, err := jobs.NewClient(pool, workers, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	queue := notify.NewQueue(client, box)
	s := &stand{pool: pool, sys: dbtest.SystemPool(t, pool), box: box, channels: &channels{},
		ids: identity.New(pool, queue, identity.Config{WebURL: "https://w.example.test", Box: box}),
		a:   dbtest.NewTenant(t, pool, "a"), b: dbtest.NewTenant(t, pool, "b"), home: dbtest.Org(t, pool)}
	s.svc = New(Config{Pool: pool, Identity: s.ids, Sessions: session.New(pool), Emails: queue, Channels: s.channels, WebURL: "https://w.example.test", MailDelivery: true})
	s.endAccounts(s.svc.AccountDeleted)
	s.second = dbtest.User(t, pool, s.a.ID, principal.RoleOwner)
	s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", dbtest.User(t, pool, s.a.ID, principal.RoleOwner))
	s.staff = s.newStaff(t, "Sam")
	s.name = "Sam (" + s.loginOf(t, s.staff) + ")"
	dbtest.Unchanged(t, pool, s.b.ID)
	return s
}

// endAccounts sets what the deletion of an account does with its support access.
func (s *stand) endAccounts(end func(ctx context.Context, tx pgx.Tx, user uuid.UUID) error) {
	none := func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) error { return nil }
	s.ids.SetDeprovisionDeps(identity.DeprovisionDeps{RevokeAccess: none, EndAgentRuns: none,
		TerminateSessions: session.New(s.pool).TerminateUserSessions, EndSupportAccess: end})
}

// newStaff is an instance admin with a second factor.
func (s *stand) newStaff(t *testing.T, name string) (id uuid.UUID) {
	t.Helper()
	id = dbtest.User(t, s.pool, s.home, principal.RoleOwner)
	s.exec(t, "UPDATE users SET instance_admin = true, name = $2, email = login || '@staff.example.test' WHERE id = $1", id, name)
	s.exec(t, "INSERT INTO totp_secret (user_id, ciphertext, key_id, confirmed_at) VALUES ($1, 'x', 'x', now())", id)
	return id
}

func (s *stand) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := s.sys.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

func one[T any](t *testing.T, s *stand, sql string, args ...any) (v T) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(context.Background(), sql, args...).Scan(&v))
	return v
}

// as is the context of user in home.
func (s *stand) as(user uuid.UUID) context.Context {
	return principal.With(context.Background(), principal.Principal{UserID: user, OrgID: s.home, Role: principal.RoleOwner, InstanceAdmin: true})
}

// ask is a request of staff to a for an hour; change alters it.
func (s *stand) ask(change ...func(*NewRequest)) NewRequest {
	in := NewRequest{OrgID: s.a.ID, RequestedBy: s.staff, Reason: reason, Ticket: "SUP-42", Role: principal.RoleAdmin, Duration: time.Hour}
	for _, c := range change {
		c(&in)
	}
	return in
}

func emergency(in *NewRequest) { in.Emergency, in.Duration = true, 30*time.Minute }

func by(user uuid.UUID) func(*NewRequest) { return func(in *NewRequest) { in.RequestedBy = user } }

func (s *stand) system(fn func(tx pgx.Tx) error) error {
	return dbx.System(context.Background(), s.pool, dbx.ReasonSupport, fn)
}

func (s *stand) create(in NewRequest) (r Request, err error) {
	err = s.system(func(tx pgx.Tx) (err error) {
		r, err = s.svc.Create(context.Background(), tx, in)
		return err
	})
	return r, err
}

func (s *stand) grant(r Request) error {
	return s.system(func(tx pgx.Tx) error {
		_, err := s.svc.Grant(context.Background(), tx, r.OrgID, *r.RequestedBy, r.Role, r.Duration, r.Reason, r.ID)
		return err
	})
}

// waiting is a request of staff to a that waits for its decision.
func (s *stand) waiting(t *testing.T, change ...func(*NewRequest)) Request {
	t.Helper()
	r, err := s.create(s.ask(change...))
	require.NoError(t, err)
	return s.now(t, r.ID)
}

// active is an access of staff to a for an hour.
func (s *stand) active(t *testing.T, change ...func(*NewRequest)) Request {
	t.Helper()
	r := s.waiting(t, change...)
	require.NoError(t, s.grant(r))
	return s.now(t, r.ID)
}

// now is the request id as it is in the database.
func (s *stand) now(t *testing.T, id uuid.UUID) Request {
	t.Helper()
	row, err := dbq.New(s.sys).GetRequest(t.Context(), id)
	require.NoError(t, err)
	return fromRow(row)
}

// timeUp moves the end of the open request r to a second ago, and the start of an access
// an hour back, so that it stays before the end.
func (s *stand) timeUp(t *testing.T, r Request) {
	t.Helper()
	s.exec(t, `WITH m AS (UPDATE membership SET expires_at = now() - interval '1 second' WHERE support_request_id = $1)
		UPDATE support_access_request SET expires_at = now() - interval '1 second', started_at = started_at - interval '1 hour' WHERE id = $1`, r.ID)
}

// owner is the principal of user as an owner of org.
func owner(org, user uuid.UUID) principal.Principal {
	return principal.Principal{UserID: user, OrgID: org, Role: principal.RoleOwner}
}

func (s *stand) members(t *testing.T, r Request) int {
	t.Helper()
	return one[int](t, s, "SELECT count(*) FROM membership WHERE support_request_id = $1", r.ID)
}

// letIn is how many memberships of r let somebody in. The row of a disabled one stays for
// the job when the clean-up is not done in time (endAccess).
func (s *stand) letIn(t *testing.T, r Request) int {
	t.Helper()
	return one[int](t, s, "SELECT count(*) FROM membership WHERE support_request_id = $1 AND disabled_at IS NULL", r.ID)
}

// all is what a request adds: the rows of a, the emails and the events of the
// installation and of the channels.
type all struct {
	rows                      map[string]int
	jobs, instance, inChannel int
}

func (s *stand) all(t *testing.T) all {
	t.Helper()
	return all{dbtest.Rows(t, s.pool, s.a.ID), one[int](t, s, "SELECT count(*) FROM river_job"),
		one[int](t, s, "SELECT count(*) FROM audit_event WHERE org_id IS NULL"), len(s.channels.events)}
}

type mail struct {
	To, Template string
	Ref          *uuid.UUID
	Data         map[string]string
}

// mails are the queued emails, oldest first.
func (s *stand) mails(t *testing.T) (out []mail) {
	t.Helper()
	rows, _ := s.sys.Query(t.Context(), "SELECT args FROM river_job WHERE kind = 'send_email' ORDER BY id")
	jobs, err := pgx.CollectRows(rows, pgx.RowTo[json.RawMessage])
	require.NoError(t, err)
	for _, raw := range jobs {
		var a notify.SendEmailArgs
		require.NoError(t, json.Unmarshal(raw, &a))
		plain, err := s.box.Open(a.SealedData, a.KeyID)
		require.NoError(t, err)
		m := mail{To: a.To, Template: a.Template, Ref: a.Ref}
		require.NoError(t, json.Unmarshal(plain, &m.Data))
		out = append(out, m)
	}
	return out
}

type event struct {
	Action, Kind, TargetType, TargetID string
	Actor                              *uuid.UUID
	Data                               map[string]any
}

// events are the support events of org, nil for the installation, oldest first.
func (s *stand) events(t *testing.T, org *uuid.UUID) []event {
	t.Helper()
	rows, _ := s.sys.Query(t.Context(), `SELECT action, actor_kind, target_type, target_id, actor_user_id, data FROM audit_event
		WHERE org_id IS NOT DISTINCT FROM $1 AND action ~ '^(instance\.)?support_access\.' ORDER BY id`, org)
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[event])
	require.NoError(t, err)
	return out
}

func actions(events []event) (out []string) {
	for _, e := range events {
		out = append(out, e.Action)
	}
	return out
}

func (s *stand) loginOf(t *testing.T, user uuid.UUID) string {
	t.Helper()
	return one[string](t, s, "SELECT login FROM users WHERE id = $1", user)
}

func (s *stand) emailOf(t *testing.T, user uuid.UUID) string {
	t.Helper()
	return one[string](t, s, "SELECT email FROM users WHERE id = $1", user)
}

// noAddress checks that the address of staff is in no event, email or notification.
func (s *stand) noAddress(t *testing.T) {
	t.Helper()
	address := s.emailOf(t, s.staff)
	require.Equal(t, address, one[string](t, s, "SELECT requester_email FROM support_access_request WHERE requested_by = $1 LIMIT 1", s.staff), "control")
	require.Zero(t, one[int](t, s, "SELECT count(*) FROM audit_event WHERE position($1 IN lower(data::text)) > 0", address))
	for _, v := range []any{s.mails(t), s.channels.events} {
		raw, err := json.Marshal(v)
		require.NoError(t, err)
		require.NotContains(t, strings.ToLower(string(raw)), address)
	}
}

// started runs op in a goroutine and returns when it waits for a lock or has ended.
func (s *stand) started(t *testing.T, op func() error) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- op() }()
	login := dbtest.LoginPool(t, s.pool)
	require.Eventually(t, func() bool { return len(done) > 0 || waiting(login) > 0 }, 20*time.Second, 5*time.Millisecond)
	return done
}

// waiters waits until n sessions wait for a lock.
func (s *stand) waiters(t *testing.T, n int) {
	t.Helper()
	login := dbtest.LoginPool(t, s.pool)
	require.Eventually(t, func() bool { return waiting(login) == n }, 20*time.Second, 5*time.Millisecond)
}

// waiting counts the sessions that wait for a lock. A COMMIT that notifies waits a moment
// for the queue of the notifications (object), behind any other session of the cluster:
// that is no wait for the locks of a transaction.
func waiting(login *pgxpool.Pool) (n int) {
	if login.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
		AND wait_event_type = 'Lock' AND NOT (wait_event = 'object' AND lower(query) = 'commit')`).Scan(&n) != nil {
		return -1
	}
	return n
}
