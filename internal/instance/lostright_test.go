package instance_test

import (
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

const lostRight = "you are no longer an instance admin: permission denied"

// late is a change by an instance admin that waits for lock ($1: the organization on,
// $2: its member) in the statement that waits names.
type late struct {
	lock, waits string
	call        func(t *testing.T, s stand, hc *http.Client, on werbottest.Tenant) error
	event       string
}

func deleteUser(t *testing.T, s stand, hc *http.Client, user uuid.UUID) error {
	t.Helper()
	_, err := werbotv1connect.NewInstanceServiceClient(hc, s.URL).DeleteUser(t.Context(), connect.NewRequest(&werbotv1.DeleteUserRequest{Email: s.emailOf(t, user)}))
	return err
}

func lateChanges() map[string]late {
	const newOrg = "LOCK TABLE org_setting IN SHARE MODE"
	return map[string]late{
		"DeleteUser": {"SELECT FROM users WHERE id = $2 AND $1::uuid IS NOT NULL FOR UPDATE", "-- name: LockUserForDeletion ",
			func(t *testing.T, s stand, hc *http.Client, on werbottest.Tenant) error {
				t.Helper()
				return deleteUser(t, s, hc, on.Member)
			},
			"instance.user.delete"},
		"CreateOrganization": {newOrg, "-- name: CreateOrgSetting ", func(t *testing.T, s stand, hc *http.Client, _ werbottest.Tenant) error {
			t.Helper()
			_, err := werbotv1connect.NewInstanceServiceClient(hc, s.URL).CreateOrganization(t.Context(),
				connect.NewRequest(&werbotv1.InstanceServiceCreateOrganizationRequest{Name: "Late", OwnerEmail: "late@example.test"}))
			return err
		}, "instance.org.create"},
		"UpdateSettings": {"SELECT FROM installation WHERE $1::uuid IS NOT NULL AND $2::uuid IS NOT NULL FOR UPDATE", "-- name: SetOrgCreation ",
			func(t *testing.T, s stand, hc *http.Client, _ werbottest.Tenant) error {
				t.Helper()
				_, err := werbotv1connect.NewInstanceServiceClient(hc, s.URL).UpdateInstanceSettings(t.Context(), connect.NewRequest(&werbotv1.UpdateInstanceSettingsRequest{
					Settings: &werbotv1.InstanceSettings{OrgCreation: "users"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"org_creation"}}}))
				return err
			}, "instance.settings.update"},
		"SuspendOrganization": {"SELECT FROM user_session WHERE org_id = $1 AND user_id = $2 FOR KEY SHARE", "-- name: DeleteOrgSessions ",
			func(t *testing.T, s stand, hc *http.Client, on werbottest.Tenant) error {
				t.Helper()
				_, err := werbotv1connect.NewInstanceServiceClient(hc, s.URL).SuspendOrganization(t.Context(),
					connect.NewRequest(&werbotv1.SuspendOrganizationRequest{OrgId: on.ID.String()}))
				return err
			}, "instance.org.suspend"},
		"CreateOwnOrganization": {newOrg, "-- name: CreateOrgSetting ", func(t *testing.T, s stand, hc *http.Client, _ werbottest.Tenant) error {
			t.Helper()
			_, err := s.create(t, hc, "Late")
			return err
		}, "instance.org.create"},
	}
}

// waits waits until a session waits for a lock in the statement that begins with query.
func waits(t *testing.T, login *pgxpool.Pool, query string) {
	t.Helper()
	require.Eventually(t, func() bool {
		var yes bool
		return login.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND starts_with(query, $1))`, query).Scan(&yes) == nil && yes
	}, 20*time.Second, 10*time.Millisecond, query)
}

// everything is what the changes of lateChanges write.
func (s stand) everything(t *testing.T) []any {
	t.Helper()
	return []any{s.count(t, "organization"), s.count(t, "organization WHERE state = 'active'"), s.count(t, "org_setting"), s.count(t, "one_time_token"),
		s.count(t, "installation WHERE org_creation = 'admins'"), s.count(t, "audit_event"), s.count(t, "river_job WHERE kind = 'send_email' AND args->>'template' <> 'host_cert_expiring'")}
}

// TestLostRightChangesNothing: an instance admin loses the right, or the account, while
// the change waits for a lock. The answer is that of RemoveInstanceAdmin, nothing is
// written, no event either, and the same change on the same object by somebody who has
// the right gets through.
func TestLostRightChangesNothing(t *testing.T) {
	s := newStand(t)
	login := dbtest.LoginPool(t, s.Pool)
	for name, c := range lateChanges() {
		for how, loss := range map[string]string{
			"right taken":     "UPDATE users SET instance_admin = false WHERE id = $1",
			"account deleted": "DELETE FROM users WHERE id = $1",
		} {
			if name == "CreateOwnOrganization" && how == "account deleted" {
				continue // nobody can own it: the database refuses
			}
			t.Run(name+", "+how, func(t *testing.T) {
				home, on := s.NewOrg(t, "home"), s.NewOrg(t, "on")
				s.makeAdmin(t, home.Admin)
				caller := s.ClientAs(t, home, home.Admin)
				s.ClientAs(t, on, on.Member)
				held, err := s.Pool.Begin(t.Context())
				require.NoError(t, err)
				defer held.Rollback(t.Context()) //nolint:errcheck // done on success
				var args []any
				if name != "CreateOrganization" && name != "CreateOwnOrganization" {
					args = []any{on.ID, on.Member}
				}
				_, err = held.Exec(t.Context(), c.lock, args...)
				require.NoError(t, err)

				done := make(chan error, 1)
				go func() { done <- c.call(t, s, caller, on) }()
				waits(t, login, c.waits)
				_, err = held.Exec(t.Context(), loss, home.Admin)
				require.NoError(t, err)
				before, people, events := s.everything(t), s.count(t, "users"), s.events(t, nil)
				require.NoError(t, held.Commit(t.Context()))
				if how == "account deleted" {
					people--
				}
				assertCode(t, connect.CodePermissionDenied, lostRight, <-done, "the caller")
				assert.Equal(t, before, s.everything(t))
				assert.Equal(t, people, s.count(t, "users"))

				require.NoError(t, c.call(t, s, s.Client, on), "control")
				assert.NotEqual(t, before, s.everything(t), "control")
				after := s.events(t, nil)
				require.Len(t, after, len(events)+1, "control")
				assert.Equal(t, c.event, after[len(events)].Action, "control")
				s.exec(t, "UPDATE installation SET org_creation = 'admins'")
			})
		}
	}
}

// TestLostRightWaitingForPlace: the right is taken while a deletion waits for the place
// that an earlier one of the same admin has, without a connection. Neither deletes
// anybody, and somebody else can delete the same accounts.
func TestLostRightWaitingForPlace(t *testing.T) {
	s := newStand(t)
	home, on := s.NewOrg(t, "home"), s.NewOrg(t, "on")
	s.makeAdmin(t, home.Admin)
	caller := s.ClientAs(t, home, home.Admin)
	held, err := s.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer held.Rollback(t.Context()) //nolint:errcheck // done on success
	_, err = held.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR UPDATE", on.Member)
	require.NoError(t, err)
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- deleteUser(t, s, caller, on.Member) }()
	waits(t, dbtest.LoginPool(t, s.Pool), "-- name: LockUserForDeletion ")
	go func() { second <- deleteUser(t, s, caller, on.Admin) }()
	time.Sleep(500 * time.Millisecond)
	require.Empty(t, second, "control: it waits")
	s.exec(t, "UPDATE users SET instance_admin = false WHERE id = $1", home.Admin)
	require.NoError(t, held.Rollback(t.Context()))
	assertCode(t, connect.CodePermissionDenied, lostRight, <-first, "with a place")
	assertCode(t, connect.CodePermissionDenied, lostRight, <-second, "after the wait for a place")
	assert.Equal(t, 2, s.count(t, "users WHERE id = ANY($1)", []uuid.UUID{on.Member, on.Admin}))
	assert.Empty(t, s.events(t, nil))
	for _, user := range []uuid.UUID{on.Member, on.Admin} {
		require.NoError(t, deleteUser(t, s, s.Client, user), "control")
	}
	assert.Len(t, s.events(t, nil), 2)
}

// TestLostRightOwnAccount: an instance admin deletes the own account. That goes through,
// and not when the right is taken while the deletion waits for the installation.
func TestLostRightOwnAccount(t *testing.T) {
	s := newStand(t)
	home := s.NewOrg(t, "home")
	s.makeAdmin(t, home.Admin)
	require.NoError(t, deleteUser(t, s, s.ClientAs(t, home, home.Admin), home.Admin), "control")
	assert.Zero(t, s.count(t, "users WHERE id = $1", home.Admin))
	events := s.events(t, nil)
	assert.Len(t, events, 1)

	s.makeAdmin(t, home.Member)
	caller := s.ClientAs(t, home, home.Member)
	held, err := s.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer held.Rollback(t.Context()) //nolint:errcheck // done on success
	_, err = held.Exec(t.Context(), "SELECT FROM installation FOR UPDATE")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- deleteUser(t, s, caller, home.Member) }()
	waits(t, dbtest.LoginPool(t, s.Pool), "SELECT FROM installation FOR UPDATE")
	_, err = held.Exec(t.Context(), "UPDATE users SET instance_admin = false WHERE id = $1", home.Member)
	require.NoError(t, err)
	require.NoError(t, held.Commit(t.Context()))
	assertCode(t, connect.CodePermissionDenied, lostRight, <-done, "the right is gone")
	assert.Equal(t, 1, s.count(t, "users WHERE id = $1", home.Member))
	assert.Equal(t, events, s.events(t, nil))
}

// TestRemoveInstanceAdminLeavesInstallation: while the account of the target is busy, the
// removal has the lock of the installation for a moment only, so that another change of
// the installation gets through, and takes the right as soon as the account is free.
func TestRemoveInstanceAdminLeavesInstallation(t *testing.T) {
	s := newStand(t)
	target := s.newAdmin(t)
	held, err := s.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer held.Rollback(t.Context()) //nolint:errcheck // done on success
	_, err = held.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR UPDATE", target)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- s.remove(t, s.Client, target.String()) }()
	waits(t, dbtest.LoginPool(t, s.Pool), "-- name: RemoveInstanceAdmin ")

	begin := time.Now()
	require.NoError(t, pgx.BeginFunc(t.Context(), s.Pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "SET LOCAL lock_timeout = '10s'")
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), "SELECT FROM installation FOR UPDATE")
		return err
	}))
	assert.Less(t, time.Since(begin), 3500*time.Millisecond)
	require.Empty(t, done, "control: the removal goes on")
	require.NoError(t, held.Rollback(t.Context()))
	require.NoError(t, <-done)
	assert.False(t, s.isAdmin(t, target))
	assert.Len(t, s.events(t, nil), 1)
}
