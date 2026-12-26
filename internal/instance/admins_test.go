package instance_test

import (
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// makeAdmin gives user the right of an instance admin, as the operator does by SQL.
func (s stand) makeAdmin(t *testing.T, user uuid.UUID) {
	t.Helper()
	s.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", user)
}

// newAdmin is an instance admin who owns an organization of their own.
func (s stand) newAdmin(t *testing.T) uuid.UUID {
	t.Helper()
	id := s.NewOrg(t, "admin").Owner
	s.makeAdmin(t, id)
	return id
}

// remove is RemoveInstanceAdmin as hc.
func (s stand) remove(t *testing.T, hc *http.Client, user string) error {
	t.Helper()
	_, err := werbotv1connect.NewInstanceServiceClient(hc, s.URL).RemoveInstanceAdmin(t.Context(),
		connect.NewRequest(&werbotv1.RemoveInstanceAdminRequest{UserId: user}))
	return err
}

func (s stand) isAdmin(t *testing.T, user uuid.UUID) bool {
	t.Helper()
	return s.count(t, "users WHERE id = $1 AND instance_admin", user) == 1
}

// console is a call that only an instance admin gets through.
func (s stand) console(t *testing.T, hc *http.Client) error {
	t.Helper()
	_, err := werbotv1connect.NewInstanceServiceClient(hc, s.URL).ListOrganizations(t.Context(), connect.NewRequest(&werbotv1.ListOrganizationsRequest{}))
	return err
}

// TestListInstanceAdmins: every instance admin and nobody else, the oldest account
// first, in pages. can_manage is what counts when another one goes.
func TestListInstanceAdmins(t *testing.T) {
	s := newStand(t)
	list := func(page, size int32) *werbotv1.ListInstanceAdminsResponse {
		t.Helper()
		res, err := s.api.ListInstanceAdmins(t.Context(), connect.NewRequest(&werbotv1.ListInstanceAdminsRequest{Page: page, PageSize: size}))
		require.NoError(t, err)
		return res.Msg
	}
	person := func(name, change string) uuid.UUID {
		t.Helper()
		tn := s.NewOrg(t, "home")
		s.exec(t, "UPDATE users SET name = $2, instance_admin = true WHERE id = $1", tn.Admin, name)
		if change != "" {
			s.exec(t, change, tn.ID)
		}
		return tn.Admin
	}
	const sso = "WITH x AS (UPDATE org_setting SET sso_enforced = true WHERE org_id = $1) "
	want := []struct {
		id      uuid.UUID
		manages bool
	}{
		{s.OwnerID, true},
		{person("a member with a password", ""), true},
		{person("disabled", "UPDATE membership SET disabled_at = now(), disabled_reason = 'test' WHERE org_id = $1"), false},
		{person("in a deleted organization", "UPDATE organization SET state = 'pending_deletion', purge_after = now() + interval '1 day' WHERE id = $1"), false},
		{person("a provider without a domain", sso+"SELECT 1"), false},
		{person("a provider with a verified domain", sso+`INSERT INTO org_domain (org_id, domain, token, verified_at) VALUES ($1, 'example.com', repeat('x', 43), now())`), true},
	}
	support, request := dbtest.NewSupport(t, s.Pool, s.NewOrg(t, "customer"))
	dbtest.GrantSupport(t, s.Pool, request)
	want = append(want, want[2])
	want[len(want)-1].id = support // support is no way to manage

	got := list(0, 0)
	assert.Zero(t, got.GetNextPage())
	require.Len(t, got.GetAdmins(), len(want))
	for i, a := range got.GetAdmins() {
		assert.Equal(t, want[i].id.String(), a.GetId())
		assert.Equal(t, want[i].manages, a.GetCanManage(), a.GetName())
		assert.Equal(t, s.emailOf(t, want[i].id), a.GetEmail())
		assert.Equal(t, 1, s.count(t, "users WHERE id = $1 AND name = $2 AND login = $3", want[i].id, a.GetName(), a.GetLogin()))
	}

	first, last := list(1, 4), list(2, 4)
	assert.Len(t, first.GetAdmins(), 4)
	assert.EqualValues(t, 2, first.GetNextPage())
	require.Len(t, last.GetAdmins(), 3)
	assert.Equal(t, want[4].id.String(), last.GetAdmins()[0].GetId())
	assert.Zero(t, last.GetNextPage())
	assert.Empty(t, s.events(t, nil), "reading is no event")
}

// TestRemoveInstanceAdmin: the right goes with one event and with it the console, at the
// next request of the sessions that are open. The memberships and sessions stay, and
// another organization has the rows that it had.
func TestRemoveInstanceAdmin(t *testing.T) {
	s := newStand(t)
	a, b := s.NewOrg(t, "a"), s.NewOrg(t, "b")
	s.exec(t, "UPDATE users SET email = 'mia@example.test' WHERE id = $1", a.Member)
	s.makeAdmin(t, a.Member)
	web, cli := s.ClientAs(t, a, a.Member), s.BearerAs(t, a, a.Member, uuid.Nil)
	for name, hc := range map[string]*http.Client{"browser": web, "CLI": cli} {
		require.NoError(t, s.console(t, hc), "control: %s", name)
	}
	rowsA, rowsB := s.rows(t, a.ID), s.rows(t, b.ID)

	require.NoError(t, s.remove(t, s.Client, a.Member.String()))
	assert.False(t, s.isAdmin(t, a.Member))
	assert.True(t, s.isAdmin(t, s.OwnerID))
	want := []event{by(s.OwnerID, "instance.admin.remove", "user", a.Member.String(), map[string]any{"email": "mia@example.test"})}
	assert.Equal(t, want, s.events(t, nil))
	for name, hc := range map[string]*http.Client{"browser": web, "CLI": cli} {
		assertCode(t, connect.CodePermissionDenied, "instance admin required", s.console(t, hc), name)
		assert.True(t, s.signedIn(t, hc), "%s: the work in the own organization goes on", name)
	}
	assert.Equal(t, rowsA, s.rows(t, a.ID))
	assert.Equal(t, rowsB, s.rows(t, b.ID))

	const missing = "instance admin not found: not found"
	assertCode(t, connect.CodeNotFound, missing, s.remove(t, s.Client, a.Member.String()), "a second call")
	assertCode(t, connect.CodeNotFound, missing, s.remove(t, s.Client, b.Owner.String()), "a person without the right")
	assertCode(t, connect.CodeNotFound, missing, s.remove(t, s.Client, uuid.NewString()), "an unknown id")
	assertCode(t, connect.CodeInvalidArgument, "", s.remove(t, s.Client, "x"), "no id")
	assert.Equal(t, want, s.events(t, nil), "a refused call is no event")
}

// TestRemoveInstanceAdminRefusesCaller: with the same instance admin as the target, a
// browser session of an instance admin with a fresh second factor gets through and
// nobody else.
func TestRemoveInstanceAdminRefusesCaller(t *testing.T) {
	s := newStand(t)
	a, target := s.NewOrg(t, "a"), s.newAdmin(t)
	s.makeAdmin(t, a.Owner)
	s.exec(t, "INSERT INTO totp_secret (user_id, ciphertext, key_id, confirmed_at) VALUES ($1, 'x', 'x', now())", a.Owner)
	fresh, old := s.ClientAs(t, a, a.Owner), s.ClientAs(t, a, a.Owner)
	s.exec(t, `UPDATE user_session SET mfa_at = now() - interval '6 minutes'
		WHERE id = (SELECT id FROM user_session WHERE user_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1)`, a.Owner)
	cli := s.BearerAs(t, a, a.Owner, uuid.Nil)
	s.exec(t, `INSERT INTO mfa_verification (org_id, user_id, binding, method)
		SELECT org_id, user_id, 'cli:' || id, 'totp' FROM cli_session WHERE user_id = $1`, a.Owner)
	list := func(hc *http.Client) error {
		_, err := werbotv1connect.NewInstanceServiceClient(hc, s.URL).ListInstanceAdmins(t.Context(), connect.NewRequest(&werbotv1.ListInstanceAdminsRequest{}))
		return err
	}
	require.NoError(t, list(old), "the list needs no fresh second factor")

	for who, c := range map[string]struct {
		hc   *http.Client
		text string
	}{
		"an old second factor":                   {old, "mfa required"},
		"a CLI token with a fresh second factor": {cli, "this needs a browser session: permission denied"},
		"an owner without the right":             {s.ClientAs(t, a, a.Admin), "instance admin required"},
		"an agent":                               {s.BearerAs(t, a, a.Member, a.AgentRun), "not allowed for agent tokens"},
	} {
		assertCode(t, connect.CodePermissionDenied, c.text, s.remove(t, c.hc, target.String()), who)
	}
	assertCode(t, connect.CodePermissionDenied, "this needs a browser session", list(cli), "the list with a CLI token")
	assertCode(t, connect.CodeUnauthenticated, "unauthenticated", s.remove(t, http.DefaultClient, target.String()), "nobody")
	assert.True(t, s.isAdmin(t, target))
	assert.Empty(t, s.events(t, nil))

	require.NoError(t, s.remove(t, fresh, target.String()), "control")
	assert.False(t, s.isAdmin(t, target))
}

// TestRemoveLastInstanceAdmin: the caller can go while another one can manage the
// installation, and stays when the other ones cannot.
func TestRemoveLastInstanceAdmin(t *testing.T) {
	s := newStand(t)
	a := s.NewOrg(t, "a")
	s.makeAdmin(t, a.Owner)
	disable := func(tn werbottest.Tenant, user uuid.UUID, on bool) {
		s.exec(t, `UPDATE membership SET disabled_at = CASE WHEN $3 THEN now() END, disabled_reason = CASE WHEN $3 THEN 'test' END
			WHERE org_id = $1 AND user_id = $2`, tn.ID, user, on)
	}
	const last = "last instance admin: another one must be able to manage the installation"
	disable(a, a.Owner, true)
	assertCode(t, connect.CodeFailedPrecondition, last, s.remove(t, s.Client, s.OwnerID.String()), "the other one is disabled")
	assert.True(t, s.isAdmin(t, s.OwnerID))
	assert.Empty(t, s.events(t, nil))

	disable(a, a.Owner, false)
	other := s.ClientAs(t, a, a.Owner)
	require.NoError(t, s.remove(t, s.Client, s.OwnerID.String()), "oneself, while another one stays")
	assert.False(t, s.isAdmin(t, s.OwnerID))
	assertCode(t, connect.CodePermissionDenied, "instance admin required", s.remove(t, s.Client, a.Owner.String()), "the console is closed")
	assert.True(t, s.signedIn(t, s.Client))

	assertCode(t, connect.CodeFailedPrecondition, last, s.remove(t, other, a.Owner.String()), "nobody is left")
	assert.True(t, s.isAdmin(t, a.Owner))
	assert.Equal(t, []event{by(s.OwnerID, "instance.admin.remove", "user", s.OwnerID.String(), map[string]any{"email": s.emailOf(t, s.OwnerID)})}, s.events(t, nil))
}

// TestRemoveInstanceAdminBusy: somebody stands in the queue of the requester or in that of
// the support access that ends, or has the account or the installation, until the database
// gives up the wait of each try. The answer says that the right is still there, nothing has
// changed, and the same call gets through later.
func TestRemoveInstanceAdminBusy(t *testing.T) {
	s := newStand(t)
	a := s.NewOrg(t, "a")
	staff, request := dbtest.NewSupport(t, s.Pool, a)
	dbtest.GrantSupport(t, s.Pool, request)
	login, log := dbtest.LoginPool(t, s.Pool), &syncBuffer{}
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewTextHandler(log, nil)))
	for name, c := range map[string]struct {
		lock  string
		waits string // the statement whose wait the test ends as statement_timeout does (57014); jobs of the server can wait too
	}{
		"the account": {"SELECT FROM users WHERE id = $2 AND $1::uuid IS NOT NULL FOR UPDATE", "-- name: RemoveInstanceAdmin "},
		"the queue": {"SELECT pg_advisory_xact_lock_shared(1465079120, hashtext($2::uuid::text)) WHERE $1::uuid IS NOT NULL",
			"SELECT pg_advisory_xact_lock($1, hashtext("},
		"the installation":   {"SELECT FROM installation WHERE $1::uuid IS NOT NULL AND $2::uuid IS NOT NULL FOR UPDATE", "SELECT FROM installation FOR UPDATE"},
		"the support access": {"SELECT pg_advisory_xact_lock(support_end_queue($1, $2))", "nothing: the wait in the COMMIT ends by itself"},
	} {
		held, err := s.Pool.Begin(t.Context())
		require.NoError(t, err)
		defer held.Rollback(t.Context()) //nolint:errcheck // a no-op after the one below
		_, err = held.Exec(t.Context(), c.lock, a.ID, staff)
		require.NoError(t, err)
		before, events := s.rows(t, a.ID), s.events(t, nil)

		begin, done := time.Now(), make(chan error, 1)
		go func() { done <- s.remove(t, s.Client, staff.String()) }()
		tries := map[string]bool{} // the transactions whose wait has ended
		require.Eventually(t, func() bool {
			rows, _ := login.Query(t.Context(), `SELECT concat_ws(' ', pid, xact_start), pg_cancel_backend(pid) FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock' AND starts_with(query, $1)`, c.waits)
			var try string
			_, err := pgx.ForEachRow(rows, []any{&try, nil}, func() error { tries[try] = true; return nil })
			require.NoError(t, err)
			return len(done) > 0
		}, 20*time.Second, 100*time.Millisecond)
		assertCode(t, connect.CodeUnavailable, "the right has not been taken away, try again later: unavailable", <-done, name)
		if name != "the support access" {
			assert.Len(t, tries, 3, name)
		}
		assert.Less(t, time.Since(begin), 9*time.Second, name) // the wait in the COMMIT is 2 s in each try
		assert.True(t, s.isAdmin(t, staff), name)
		assert.Equal(t, before, s.rows(t, a.ID), name)
		assert.Equal(t, events, s.events(t, nil), name)
		assert.Equal(t, "open", dbtest.SupportState(t, s.Pool, request), name)
		require.NoError(t, held.Rollback(t.Context()))
	}
	assert.Equal(t, 4, strings.Count(log.String(), `msg="database busy: a change is given up" tries=3 err=`))

	require.NoError(t, s.remove(t, s.Client, staff.String()), "control: the same call later")
	assert.False(t, s.isAdmin(t, staff))
	assert.Equal(t, "requester_not_admin", dbtest.SupportState(t, s.Pool, request))
}
