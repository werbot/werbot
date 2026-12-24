package supportaccess

import (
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
	assert.Equal(t, []Active{{short.ID, short.ExpiresAt, "Olaf (" + s.loginOf(t, *short.RequestedBy) + ")", false}, {long.ID, long.ExpiresAt, s.name, false}}, banner(s.a))
	assert.Empty(t, banner(s.b), "of another organization")
}
