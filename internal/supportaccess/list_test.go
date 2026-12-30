package supportaccess

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestListGet: a manager sees the requests to the own organization, a person the own
// ones in every organization, and nobody more.
func TestListGet(t *testing.T) {
	s := newStand(t)
	olaf := s.newStaff(t, "Olaf")
	c := dbtest.NewTenant(t, s.pool, "c")
	inC := func(in *NewRequest) { in.OrgID = c.ID }
	first, second, third := s.active(t), s.waiting(t, inC), s.waiting(t, by(olaf))
	staff := principal.Principal{UserID: s.staff, OrgID: s.home, Role: principal.RoleMember}
	admin := principal.Principal{UserID: s.a.Admin, OrgID: s.a.ID, Role: principal.RoleAdmin}
	list := func(p principal.Principal, mine bool, status string) (ids []uuid.UUID) {
		t.Helper()
		rs, err := s.svc.List(t.Context(), p, mine, status)
		require.NoError(t, err)
		for _, r := range rs {
			ids = append(ids, r.ID)
			assert.Equal(t, map[uuid.UUID]string{s.a.ID: s.a.Name, c.ID: c.Name}[r.OrgID], r.OrgName)
		}
		return ids
	}
	ids := func(rs ...Request) (out []uuid.UUID) {
		for _, r := range rs {
			out = append(out, r.ID)
		}
		return out
	}
	assert.Equal(t, ids(third, first), list(owner(s.a.ID, s.a.Owner), false, ""), "newest first")
	assert.Equal(t, ids(third, first), list(admin, false, ""))
	assert.Equal(t, ids(first), list(admin, false, "active"))
	assert.Empty(t, list(admin, false, "revoked"))
	assert.Empty(t, list(admin, true, ""), "none of the own")
	assert.Equal(t, ids(second), list(owner(c.ID, c.Owner), false, ""))
	assert.Empty(t, list(owner(s.b.ID, s.b.Owner), false, ""))
	assert.Equal(t, ids(second, first), list(staff, true, ""))
	assert.Equal(t, ids(second), list(staff, true, "pending"))
	_, err := s.svc.List(t.Context(), staff, false, "")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)

	get := func(p principal.Principal, r Request) error {
		got, err := s.svc.Get(t.Context(), p, r.ID)
		if err != nil {
			assert.Empty(t, got)
			return err
		}
		want := s.now(t, r.ID)
		want.OrgName = got.OrgName
		assert.Equal(t, want, got)
		return nil
	}
	require.NoError(t, get(admin, first))
	require.NoError(t, get(staff, first))
	require.NoError(t, get(staff, second))
	require.NoError(t, get(owner(s.home, s.staff), second), "an owner of another organization, who asked")
	for name, p := range map[string]principal.Principal{"a member": {UserID: s.a.Member, OrgID: s.a.ID, Role: principal.RoleMember},
		"an owner of another organization": owner(s.b.ID, s.b.Owner), "another one of support": {UserID: olaf, OrgID: s.home, Role: principal.RoleMember}} {
		require.ErrorIs(t, get(p, first), apperr.ErrNotFound, name)
	}
	require.ErrorIs(t, get(admin, second), apperr.ErrNotFound)
}

// TestListLimit: a list has the newest 200 requests.
func TestListLimit(t *testing.T) {
	s := newStand(t)
	s.exec(t, `INSERT INTO support_access_request (org_id, requested_by, requester_name, requester_email, reason, role, duration, status, expires_at, created_at)
		SELECT $1, $2, 'Sam', '', 'A session does not start', 'admin', '1 hour', 'expired', now(), now() - n * interval '1 minute' FROM generate_series(1, 201) n`, s.a.ID, s.staff)
	for _, mine := range []bool{false, true} {
		p := owner(s.a.ID, s.a.Owner)
		if mine {
			p = principal.Principal{UserID: s.staff}
		}
		got, err := s.svc.List(t.Context(), p, mine, "")
		require.NoError(t, err)
		require.Len(t, got, 200)
		assert.Equal(t, one[time.Time](t, s, "SELECT min(created_at) FROM (SELECT created_at FROM support_access_request ORDER BY created_at DESC LIMIT 200) x").UTC(),
			got[199].CreatedAt.UTC())
	}
}

// TestListKeepsOpenRequests: requests that are over, however many and however new, push
// none that is open out of a list, neither of the organization nor of the person.
func TestListKeepsOpenRequests(t *testing.T) {
	s := newStand(t)
	c := dbtest.NewTenant(t, s.pool, "c")
	running, inC, waits := s.active(t), s.waiting(t, func(in *NewRequest) { in.OrgID = c.ID }), s.waiting(t, by(s.newStaff(t, "Olaf")))
	s.exec(t, `INSERT INTO support_access_request (org_id, requested_by, requester_name, requester_email, reason, role, duration, status, expires_at, created_at)
		SELECT $1, $2, 'Sam', '', 'A session does not start', 'admin', '1 hour', 'expired', now(), now() + n * interval '1 minute' FROM generate_series(1, 201) n`, s.a.ID, s.staff)
	for name, list := range map[string]struct {
		p    principal.Principal
		mine bool
		open []uuid.UUID
	}{
		"organization": {owner(s.a.ID, s.a.Owner), false, []uuid.UUID{waits.ID, running.ID}},
		"person":       {principal.Principal{UserID: s.staff}, true, []uuid.UUID{inC.ID, running.ID}},
	} {
		got, err := s.svc.List(t.Context(), list.p, list.mine, "")
		require.NoError(t, err)
		require.Len(t, got, 200, name)
		assert.Equal(t, list.open, []uuid.UUID{got[0].ID, got[1].ID}, name)
		assert.True(t, slices.IsSortedFunc(got[2:], func(a, b Request) int { return b.CreatedAt.Compare(a.CreatedAt) }), "%s: then the newest", name)
		assert.Equal(t, one[time.Time](t, s, "SELECT max(created_at) FROM support_access_request").UTC(), got[2].CreatedAt.UTC(), name)
	}
	got, err := s.svc.List(t.Context(), owner(s.b.ID, s.b.Owner), false, "")
	require.NoError(t, err)
	assert.Empty(t, got)
}

// TestListShowsWhatIsOver: a request that is over by its time or because the person lost
// the right shows at once as support.expire leaves it, with the same end, also under the
// filters. It comes after the open ones, although it is newer.
func TestListShowsWhatIsOver(t *testing.T) {
	timeUp := func(t *testing.T, s *stand, r Request) { s.timeUp(t, r) }
	sql := func(sql string) func(*testing.T, *stand, Request) {
		return func(t *testing.T, s *stand, r Request) { s.exec(t, sql, r.ID) }
	}
	for name, c := range map[string]struct {
		begin func(*stand, *testing.T, ...func(*NewRequest)) Request
		over  func(*testing.T, *stand, Request)
		want  string
	}{
		"time of an access":         {(*stand).active, timeUp, statusEnded},
		"time of a request":         {(*stand).waiting, timeUp, "expired"},
		"no instance admin":         {(*stand).active, sql("UPDATE users SET instance_admin = false WHERE id = (SELECT requested_by FROM support_access_request WHERE id = $1)"), statusEnded},
		"disabled by SCIM":          {(*stand).active, sql("UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE support_request_id = $1"), statusEnded},
		"disabled before the start": {(*stand).active, sql("UPDATE membership SET disabled_at = now() - interval '1 hour', disabled_reason = 'scim' WHERE support_request_id = $1"), statusEnded},
		"SCIM, then the time": {(*stand).active, func(t *testing.T, s *stand, r Request) {
			sql("UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE support_request_id = $1")(t, s, r)
			s.timeUp(t, r)
		}, statusEnded},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			open := s.active(t, by(s.newStaff(t, "Olaf")))
			r := c.begin(s, t)
			managers, person := owner(s.a.ID, s.a.Owner), principal.Principal{UserID: s.staff}
			shown := func(p principal.Principal, status string) (found []Request) {
				t.Helper()
				list, err := s.svc.List(t.Context(), p, p.OrgID != s.a.ID, status)
				require.NoError(t, err)
				for i, got := range list {
					if got.ID == r.ID {
						assert.Equal(t, len(list)-1, i, "after the open ones")
						found = append(found, got)
					}
				}
				return found
			}
			require.Len(t, shown(person, r.Status), 1, "control")
			c.over(t, s, r)
			require.Equal(t, r.Status, s.now(t, r.ID).Status, "control: nobody has closed it")

			var before []Request
			for _, p := range []principal.Principal{managers, person} {
				for _, status := range []string{statusPending, statusActive, "denied", "expired", statusRevoked, statusEnded} {
					assert.Equal(t, status == c.want, len(shown(p, status)) == 1, status)
				}
				got, err := s.svc.Get(t.Context(), p, r.ID)
				require.NoError(t, err)
				before = append(append(before, got), shown(p, "")...)
			}
			require.NoError(t, s.svc.Expire(t.Context()))
			require.Equal(t, c.want, s.now(t, r.ID).Status, "control: closed")
			after := s.now(t, r.ID)
			after.OrgName = s.a.Name
			assert.Equal(t, []Request{after, after, after, after}, before)
			assert.Equal(t, open, s.now(t, open.ID))
		})
	}
}

// TestActive: the banner names the accesses that go on, the next one to end first, in
// the transaction of any member.
func TestActive(t *testing.T) {
	s := newStand(t)
	banner := func(org dbtest.Tenant) (out []Active) {
		t.Helper()
		require.NoError(t, dbx.InOrg(t.Context(), s.pool, org.ID, org.Member, func(tx pgx.Tx) (err error) {
			out, err = s.svc.Active(t.Context(), tx, s.a.ID)
			return err
		}))
		return out
	}
	assert.Empty(t, banner(s.a))
	long := s.active(t, func(in *NewRequest) { in.Duration = 2 * time.Hour })
	short := s.active(t, by(s.newStaff(t, "Olaf")))
	over, ended := s.active(t, by(s.newStaff(t, "Ann"))), s.active(t, by(s.newStaff(t, "Eve")))
	s.waiting(t, by(s.newStaff(t, "Tom")))
	s.timeUp(t, over)
	_, err := s.svc.Revoke(t.Context(), owner(s.a.ID, s.a.Owner), ended.ID)
	require.NoError(t, err)
	assert.Equal(t, []Active{{short.ID, short.ExpiresAt, "Olaf (" + s.loginOf(t, *short.RequestedBy) + ")", false, ""}, {long.ID, long.ExpiresAt, s.name, false, ""}}, banner(s.a))
	assert.Empty(t, banner(s.b), "of another organization")
}
