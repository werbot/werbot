package supportaccess

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk/recordings"
)

// lifecycle is the real one with the service of s. signOut ends the sign-ins, after the
// support access.
func (s *stand) lifecycle(signOut func(context.Context, pgx.Tx, uuid.UUID) error) *orglife.Lifecycle {
	return s.lifecycleWith(s.svc, signOut)
}

func (s *stand) lifecycleWith(support orglife.Support, signOut func(context.Context, pgx.Tx, uuid.UUID) error) *orglife.Lifecycle {
	return orglife.NewLifecycle(s.pool, orglife.NewStores(nil, nil, "disk", http.DefaultClient, nil),
		func(context.Context) ([]recordings.Window, error) { return nil, nil }, signOut, support, slog.New(slog.DiscardHandler))
}

// olaf is an instance admin of home (newLossStand).
func (s *stand) olaf(t *testing.T) principal.Principal {
	t.Helper()
	return principal.Principal{UserID: one[uuid.UUID](t, s, "SELECT id FROM users WHERE name = 'Olaf'"), OrgID: s.home, InstanceAdmin: true}
}

// deleteOrg is the deletion of a by Olaf.
func (s *stand) deleteOrg(t *testing.T, signOut func(context.Context, pgx.Tx, uuid.UUID) error) error {
	t.Helper()
	_, err := s.lifecycle(signOut).DeleteByAdmin(context.Background(), s.olaf(t), s.a.ID)
	return err
}

// nothingOpen checks that a is being deleted and that nobody has access or waits for it,
// and that the end of each request is in both journals once.
func (s *stand) nothingOpen(t *testing.T) {
	t.Helper()
	assert.Equal(t, orgstate.PendingDeletion, one[string](t, s, "SELECT state FROM organization WHERE id = $1", s.a.ID))
	assert.Zero(t, one[int](t, s, "SELECT count(*) FROM membership WHERE org_id = $1 AND support_request_id IS NOT NULL", s.a.ID))
	assert.Zero(t, one[int](t, s, "SELECT count(*) FROM support_access_request WHERE org_id = $1 AND status IN ('pending', 'active')", s.a.ID))
	assert.Zero(t, one[int](t, s, `SELECT count(*) FROM support_access_request r WHERE org_id = $1 AND 1 <> (SELECT count(*) FROM audit_event e
		WHERE e.org_id = r.org_id AND e.target_id = r.id::text AND e.action ~ '^support_access\.(end|expire|revoke|deny|withdraw)$')`, s.a.ID), "one end of each")
}

// live is a live session of user in org.
func (s *stand) live(t *testing.T, org, user uuid.UUID) (id uuid.UUID) {
	t.Helper()
	return one[uuid.UUID](t, s, "INSERT INTO session (org_id, user_id, client_ip) VALUES ($1, $2, '10.0.0.1') RETURNING id", org, user)
}

// asked is the reason for which the session id was asked to end.
func (s *stand) asked(t *testing.T, id uuid.UUID) string {
	t.Helper()
	return one[string](t, s, "SELECT CASE WHEN terminate_requested_at IS NOT NULL THEN terminate_reason ELSE '' END FROM session WHERE id = $1", id)
}

// TestSupportAccessEndsOnDeletion: with the deletion of the organization, by an owner or
// by an instance admin, the access ends and the request that waits expires: no owner has
// denied it. Both journals say why, and the live session of support is asked to end, that
// of a member not by this. Whoever takes the deletion back brings neither back, but both
// can ask again, for an emergency access too. The other organization keeps its own.
func TestSupportAccessEndsOnDeletion(t *testing.T) {
	for name, way := range map[string]struct {
		remove, restore func(t *testing.T, s *stand, life *orglife.Lifecycle) error
	}{
		"owner": {
			func(t *testing.T, s *stand, life *orglife.Lifecycle) error {
				_, err := life.Delete(t.Context(), owner(s.a.ID, s.a.Owner), one[string](t, s, "SELECT name FROM organization WHERE id = $1", s.a.ID))
				return err
			}, func(t *testing.T, s *stand, life *orglife.Lifecycle) error {
				return life.Restore(t.Context(), owner(s.a.ID, s.a.Owner))
			}},
		"instance admin": {
			func(t *testing.T, s *stand, life *orglife.Lifecycle) error {
				_, err := life.DeleteByAdmin(t.Context(), s.olaf(t), s.a.ID)
				return err
			}, func(t *testing.T, s *stand, life *orglife.Lifecycle) error {
				return life.Resume(t.Context(), s.olaf(t), s.a.ID)
			}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLossStand(t)
			c, life, olaf := dbtest.NewTenant(t, s.pool, "c"), s.lifecycle(s.ids.RevokeOrgSessions), s.olaf(t).UserID
			inC := func(in *NewRequest) { in.OrgID = c.ID }
			activeC, pendingC := s.active(t, inC), s.waiting(t, inC, by(olaf))
			active, pending := s.active(t), s.waiting(t, by(olaf))
			ofStaff, ofMember, ofStaffC := s.live(t, s.a.ID, s.staff), s.live(t, s.a.ID, s.a.Member), s.live(t, c.ID, s.staff)
			dbtest.Unchanged(t, s.pool, c.ID)
			_, err := s.ids.Membership(t.Context(), s.a.ID, s.staff)
			require.NoError(t, err, "control")
			mails, inOrg, inInstance := s.mails(t), len(s.events(t, &s.a.ID)), len(s.events(t, nil))

			require.NoError(t, way.remove(t, s, life))
			s.nothingOpen(t)
			ended, expired := s.now(t, active.ID), s.now(t, pending.ID)
			for _, r := range []Request{ended, expired} {
				assert.Equal(t, map[uuid.UUID]string{active.ID: "ended", pending.ID: "expired"}[r.ID], r.Status)
				assert.Nil(t, r.DecidedBy)
				assert.False(t, one[bool](t, s, "SELECT expires_at > now() FROM support_access_request WHERE id = $1", r.ID))
			}
			assert.Equal(t, "support_access", s.asked(t, ofStaff))
			assert.Empty(t, s.asked(t, ofMember))
			ends := func(more map[uuid.UUID]map[string]any, prefix string) (out []event) {
				for _, r := range []Request{active, pending} {
					id := r.ID.String()
					data := map[string]any{"support_request_id": id, "reason": "organization_deleted"}
					for k, v := range more[r.ID] {
						data[k] = v
					}
					out = append(out, event{prefix + map[uuid.UUID]string{active.ID: "end", pending.ID: "expire"}[r.ID], "system", "support_access_request", id, nil, data})
				}
				return out
			}
			org := map[string]any{"org_id": s.a.ID.String()}
			assert.ElementsMatch(t, ends(map[uuid.UUID]map[string]any{active.ID: {"requester_name": active.RequesterName}, pending.ID: {"requester_name": pending.RequesterName}}, "support_access."),
				s.events(t, &s.a.ID)[inOrg:])
			assert.ElementsMatch(t, ends(map[uuid.UUID]map[string]any{active.ID: org, pending.ID: org}, "instance.support_access."), s.events(t, nil)[inInstance:])
			assert.Equal(t, mails, s.mails(t))

			before := s.all(t)
			require.NoError(t, s.svc.Expire(t.Context()))
			require.NoError(t, way.restore(t, s, life))
			assert.Equal(t, orgstate.Active, one[string](t, s, "SELECT state FROM organization WHERE id = $1", s.a.ID))
			assert.Equal(t, []Request{ended, expired}, []Request{s.now(t, active.ID), s.now(t, pending.ID)})
			assert.Equal(t, before.rows["membership"], s.all(t).rows["membership"])
			_, err = s.ids.Membership(t.Context(), s.a.ID, s.staff)
			require.ErrorIs(t, err, apperr.ErrNotFound)
			assert.Len(t, s.events(t, &s.a.ID), inOrg+2)
			assert.Equal(t, []Request{activeC, pendingC}, []Request{s.now(t, activeC.ID), s.now(t, pendingC.ID)})
			assert.Equal(t, 1, s.members(t, activeC))
			assert.Empty(t, s.asked(t, ofStaffC))

			s.waiting(t)
			_, err = s.create(s.ask(emergency, by(olaf)))
			require.NoError(t, err, "nobody has denied anything")
		})
	}
}

// TestSuspensionKeepsAccess: a suspension ends no access and closes no request. The owner
// decides and revokes meanwhile, the time goes on, and nobody was asked to end anything.
func TestSuspensionKeepsAccess(t *testing.T) {
	s := newLossStand(t)
	p, olaf := owner(s.a.ID, s.a.Owner), s.olaf(t)
	active, pending, session := s.active(t), s.waiting(t, by(olaf.UserID)), s.live(t, s.a.ID, s.staff)
	before := s.all(t)
	require.NoError(t, s.lifecycle(s.ids.RevokeOrgSessions).Suspend(t.Context(), olaf, s.a.ID))
	assert.Equal(t, orgstate.Suspended, one[string](t, s, "SELECT state FROM organization WHERE id = $1", s.a.ID))
	assert.Equal(t, []Request{active, pending}, []Request{s.now(t, active.ID), s.now(t, pending.ID)})
	assert.Equal(t, before.rows["membership"], s.all(t).rows["membership"])
	assert.Empty(t, s.asked(t, session))

	_, err := s.svc.Approve(t.Context(), p, pending.ID)
	require.NoError(t, err)
	_, err = s.svc.Revoke(t.Context(), p, pending.ID)
	require.NoError(t, err)
	s.timeUp(t, active)
	require.NoError(t, s.svc.Expire(t.Context()))
	assert.Equal(t, "ended", s.now(t, active.ID).Status)
	assert.Zero(t, s.members(t, active))
}

// TestOrgDeletionFailsWhole: when the end of one access fails, or anything after it, the
// organization is not deleted and all accesses go on.
func TestOrgDeletionFailsWhole(t *testing.T) {
	s := newLossStand(t)
	olaf, lost := s.olaf(t).UserID, errors.New("lost")
	active, second, pending := s.active(t), s.active(t, by(olaf)), s.waiting(t, by(s.newStaff(t, "Mia")))
	session := s.live(t, s.a.ID, s.staff)
	before := s.all(t)
	unchanged := func(name string) {
		t.Helper()
		assert.Equal(t, orgstate.Active, one[string](t, s, "SELECT state FROM organization WHERE id = $1", s.a.ID), name)
		assert.Equal(t, before, s.all(t), name)
		assert.Equal(t, []Request{active, second, pending}, []Request{s.now(t, active.ID), s.now(t, second.ID), s.now(t, pending.ID)}, name)
		assert.Empty(t, s.asked(t, session), name)
	}
	ids := &failsSecond{Identity: s.ids, err: lost}
	s.svc.cfg.Identity = ids
	require.ErrorIs(t, s.deleteOrg(t, s.ids.RevokeOrgSessions), lost)
	assert.Equal(t, 2, ids.calls, "control: one has ended before")
	unchanged("the second end")
	s.svc.cfg.Identity = s.ids
	require.ErrorIs(t, s.deleteOrg(t, func(context.Context, pgx.Tx, uuid.UUID) error { return lost }), lost)
	unchanged("the sign-out")
	require.NoError(t, s.deleteOrg(t, s.ids.RevokeOrgSessions), "control")
	s.nothingOpen(t)
}

// failsSecond fails after it has ended the second membership.
type failsSecond struct {
	Identity
	calls int
	err   error
}

func (f *failsSecond) RemoveSupportMember(ctx context.Context, tx pgx.Tx, orgID, userID, requestID uuid.UUID) error {
	f.calls++
	err := f.Identity.RemoveSupportMember(ctx, tx, orgID, userID, requestID)
	if f.calls == 2 {
		err = f.err
	}
	return err
}
