package supportaccess

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// verdict is a decision of an owner.
type verdict = func(ctx context.Context, p principal.Principal, id uuid.UUID) (Request, error)

// decisions are the decisions of an owner, each with a request that it takes.
func (s *stand) decisions() map[string]struct {
	do    verdict
	ready func(*testing.T, ...func(*NewRequest)) Request
} {
	return map[string]struct {
		do    verdict
		ready func(*testing.T, ...func(*NewRequest)) Request
	}{"approve": {s.svc.Approve, s.waiting}, "deny": {s.svc.Deny, s.waiting}, "revoke": {s.svc.Revoke, s.active}}
}

// TestApprove: an owner starts the access that was asked for, from now. The journal has
// the decision of the owner, then the start.
func TestApprove(t *testing.T) {
	s := newStand(t)
	r := s.waiting(t)
	got, err := s.svc.Approve(t.Context(), owner(s.a.ID, s.second), r.ID)
	require.NoError(t, err)
	assert.Equal(t, s.now(t, r.ID), got)
	assert.Equal(t, "active", got.Status)
	assert.Equal(t, &s.second, got.DecidedBy)
	assert.Equal(t, got.StartedAt, got.DecidedAt)
	assert.Equal(t, got.StartedAt.Add(time.Hour), got.ExpiresAt)
	assert.Equal(t, 1, one[int](t, s, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2 AND role = 'admin' AND expires_at = $3 AND support_request_id = $4",
		s.a.ID, s.staff, got.ExpiresAt, r.ID))
	events := s.events(t, &s.a.ID)
	assert.Equal(t, []string{"support_access.request", "support_access.approve", "support_access.start"}, actions(events))
	assert.Equal(t, event{"support_access.approve", "user", "support_access_request", r.ID.String(), &s.second,
		map[string]any{"support_request_id": r.ID.String(), "requester_name": s.name}}, events[1])
}

// TestApproveCommitFails: an owner is not told that the access has started when the
// commit fails.
func TestApproveCommitFails(t *testing.T) {
	s := newStand(t)
	r := s.waiting(t)
	s.svc.cfg.Identity = otherRole{s.ids}
	got, err := s.svc.Approve(t.Context(), owner(s.a.ID, s.a.Owner), r.ID)
	require.ErrorContains(t, err, "membership_support_request_fk")
	assert.Empty(t, got)
	assert.Equal(t, r, s.now(t, r.ID))
}

// TestApproveRejects: nothing starts from a request that is decided, over or of
// another organization, nor in an organization that is being deleted.
func TestApproveRejects(t *testing.T) {
	s := newStand(t)
	r, by := s.waiting(t), owner(s.a.ID, s.a.Owner)
	refuse := func(want error, p principal.Principal, id uuid.UUID, why string) {
		t.Helper()
		before := s.all(t)
		was := s.now(t, r.ID)
		_, err := s.svc.Approve(t.Context(), p, id)
		require.ErrorIs(t, err, want, why)
		assert.Equal(t, before, s.all(t), why)
		assert.Equal(t, was, s.now(t, r.ID), why)
	}
	refuse(apperr.ErrNotFound, by, uuid.New(), "no such request")
	refuse(apperr.ErrNotFound, owner(s.b.ID, s.b.Owner), r.ID, "an owner of another organization")
	for _, state := range []string{"denied", "expired"} {
		s.exec(t, "UPDATE support_access_request SET status = $2 WHERE id = $1", r.ID, state)
		refuse(ErrNotPending, by, r.ID, state)
	}
	s.exec(t, "UPDATE support_access_request SET status = 'pending', expires_at = now() - interval '1 second' WHERE id = $1", r.ID)
	refuse(ErrNotPending, by, r.ID, "too late")
	s.exec(t, "UPDATE support_access_request SET expires_at = now() + interval '1 minute' WHERE id = $1", r.ID)
	s.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now() + interval '1 day' WHERE id = $1", s.a.ID)
	refuse(orgstate.ErrPendingDeletion, by, r.ID, "pending deletion")
	s.exec(t, "UPDATE organization SET state = 'suspended', purge_after = NULL WHERE id = $1", s.a.ID)
	_, err := s.svc.Approve(t.Context(), by, r.ID)
	require.NoError(t, err, "control: a suspended organization")
	refuse(ErrNotPending, by, r.ID, "active")
}

// TestApproveRechecksRequester: the requester has lost what the request asks for.
func TestApproveRechecksRequester(t *testing.T) {
	s := newStand(t)
	r := s.waiting(t)
	refuse := func(want error, text string) {
		t.Helper()
		before := s.all(t)
		_, err := s.svc.Approve(t.Context(), owner(s.a.ID, s.a.Owner), r.ID)
		require.ErrorIs(t, err, want)
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
		assert.EqualError(t, err, text+": failed precondition")
		assert.Equal(t, before, s.all(t))
		assert.Equal(t, r.Status, s.now(t, r.ID).Status)
	}
	s.exec(t, "UPDATE users SET instance_admin = false WHERE id = $1", s.staff)
	refuse(ErrNotAdmin, "requester is no longer an instance admin")
	s.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", s.staff)
	s.exec(t, "UPDATE totp_secret SET confirmed_at = NULL WHERE user_id = $1", s.staff)
	refuse(ErrNoMFAFactor, "mfa factor required for support access")
	s.exec(t, "UPDATE totp_secret SET confirmed_at = now() WHERE user_id = $1", s.staff)
	s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND user_id = $2", s.home, s.staff)
	refuse(ErrNoOwnOrg, "requester needs an enabled membership in an organization of their own that is neither blocked nor being deleted, and no disabled membership in any")
	s.exec(t, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE org_id = $1 AND user_id = $2", s.home, s.staff)
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.a.ID, s.staff)
	refuse(apperr.ErrFailedPrecondition, "already a member of the organization")
	s.exec(t, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", s.a.ID, s.staff)
	_, err := s.svc.Approve(t.Context(), owner(s.a.ID, s.a.Owner), r.ID)
	require.NoError(t, err, "control")
}

// TestApproveWaitsForAdminChange: the right is taken away while the approval waits for
// the account.
func TestApproveWaitsForAdminChange(t *testing.T) {
	s := newStand(t)
	r := s.waiting(t)
	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // done on success
	_, err = tx.Exec(t.Context(), "UPDATE users SET instance_admin = false WHERE id = $1", s.staff)
	require.NoError(t, err)
	done := s.started(t, func() error {
		_, err := s.svc.Approve(context.Background(), owner(s.a.ID, s.a.Owner), r.ID)
		return err
	})
	require.Empty(t, done, "it waits")
	require.NoError(t, tx.Commit(t.Context()))
	require.ErrorIs(t, <-done, ErrNotAdmin)
	assert.Zero(t, s.members(t, r))
}

// TestDecisionNeedsOwner: only a person who is an enabled owner decides, whatever the
// session says.
func TestDecisionNeedsOwner(t *testing.T) {
	s := newStand(t)
	run, disabled := uuid.New(), one[uuid.UUID](t, s, "SELECT user_id FROM membership WHERE org_id = $1 AND disabled_at IS NOT NULL", s.a.ID)
	good := owner(s.a.ID, s.a.Owner)
	change := func(fn func(*principal.Principal)) principal.Principal { p := good; fn(&p); return p }
	other := s.active(t, by(s.newStaff(t, "Olaf")))
	for name, d := range s.decisions() {
		r := d.ready(t)
		before := s.all(t)
		for who, p := range map[string]principal.Principal{
			"an admin": {UserID: s.a.Admin, OrgID: s.a.ID, Role: principal.RoleAdmin}, "a member": {UserID: s.a.Member, OrgID: s.a.ID, Role: principal.RoleMember},
			"an admin who says owner":  owner(s.a.ID, s.a.Admin),
			"a disabled owner":         owner(s.a.ID, disabled),
			"an owner of another one":  owner(s.a.ID, s.b.Owner),
			"nobody":                   {OrgID: s.a.ID},
			"an owner by session only": change(func(p *principal.Principal) { p.Role = principal.RoleMember }),
			"an agent of the owner":    change(func(p *principal.Principal) { p.RunID = &run }),
			"the requester":            {UserID: s.staff, OrgID: s.a.ID, Role: principal.RoleAdmin, SupportRequestID: &r.ID},
			"the requester as owner":   {UserID: s.staff, OrgID: s.a.ID, Role: principal.RoleOwner},
			"another one of support":   {UserID: *other.RequestedBy, OrgID: s.a.ID, Role: principal.RoleOwner, SupportRequestID: &other.ID},
			"support in the session":   change(func(p *principal.Principal) { p.SupportRequestID = &other.ID }),
		} {
			_, err := d.do(t.Context(), p, r.ID)
			require.ErrorIs(t, err, apperr.ErrPermissionDenied, "%s: %s", name, who)
		}
		require.Equal(t, before, s.all(t), name)
		require.Equal(t, r, s.now(t, r.ID), name)
		_, err := d.do(t.Context(), good, r.ID)
		require.NoError(t, err, "control: %s", name)
		if cur := s.now(t, r.ID); cur.Status == statusActive {
			_, err := s.svc.Revoke(t.Context(), good, r.ID)
			require.NoError(t, err)
		}
	}
}

// TestDecisionRereadsOwner: the role is taken away while the decision waits.
func TestDecisionRereadsOwner(t *testing.T) {
	for _, change := range []string{"role = 'admin'", "disabled_at = now(), disabled_reason = 'scim'"} {
		s := newStand(t)
		decisions := s.decisions()
		delete(decisions, "revoke") // TestRevokeRereadsOwner
		for name, d := range decisions {
			t.Run(name+" "+change, func(t *testing.T) {
				r := d.ready(t)
				before := s.all(t)
				tx, err := s.sys.Begin(t.Context())
				require.NoError(t, err)
				defer tx.Rollback(context.Background()) //nolint:errcheck // done on success
				_, err = tx.Exec(t.Context(), "UPDATE membership SET "+change+" WHERE org_id = $1 AND user_id = $2", s.a.ID, s.second)
				require.NoError(t, err)
				done := s.started(t, func() error { _, err := d.do(context.Background(), owner(s.a.ID, s.second), r.ID); return err })
				require.Empty(t, done, "it waits")
				require.NoError(t, tx.Commit(t.Context()))
				require.ErrorIs(t, <-done, apperr.ErrPermissionDenied)
				assert.Equal(t, before, s.all(t))
				assert.Equal(t, r, s.now(t, r.ID))

				s.exec(t, "UPDATE membership SET role = 'owner', disabled_at = NULL, disabled_reason = NULL WHERE org_id = $1 AND user_id = $2", s.a.ID, s.second)
				_, err = s.svc.End(t.Context(), principal.Principal{UserID: s.staff}, r.ID) // room for the next one
				require.NoError(t, err)
			})
		}
	}
}

// TestDeny: the request is closed for good, by the owner.
func TestDeny(t *testing.T) {
	s := newStand(t)
	r := s.waiting(t)
	_, err := s.svc.Deny(t.Context(), owner(s.b.ID, s.b.Owner), r.ID)
	require.ErrorIs(t, err, apperr.ErrNotFound)
	require.Equal(t, r.Status, s.now(t, r.ID).Status)

	got, err := s.svc.Deny(t.Context(), owner(s.a.ID, s.a.Owner), r.ID)
	require.NoError(t, err)
	assert.Equal(t, s.now(t, r.ID), got)
	assert.Equal(t, "denied", got.Status)
	assert.Equal(t, &s.a.Owner, got.DecidedBy)
	assert.NotNil(t, got.DecidedAt)
	assert.Zero(t, s.members(t, r))
	events := s.events(t, &s.a.ID)
	assert.Equal(t, event{"support_access.deny", "user", "support_access_request", r.ID.String(), &s.a.Owner,
		map[string]any{"support_request_id": r.ID.String(), "requester_name": s.name}}, events[len(events)-1])
	before := s.all(t)
	for _, do := range []verdict{s.svc.Deny, s.svc.Approve} {
		_, err = do(t.Context(), owner(s.a.ID, s.a.Owner), r.ID)
		require.ErrorIs(t, err, ErrNotPending)
	}
	assert.Equal(t, before, s.all(t))
	s.waiting(t) // the person can ask again
}

// TestRevoke: an owner ends the access at once, also while the organization is
// suspended or waits for its deletion and somebody has its row. Who approved stays.
func TestRevoke(t *testing.T) {
	s := newStand(t)
	r := s.waiting(t)
	revoke := func(org, user uuid.UUID) (Request, error) { return s.svc.Revoke(t.Context(), owner(org, user), r.ID) }
	_, err := revoke(s.a.ID, s.a.Owner)
	require.ErrorIs(t, err, ErrNotActive, "pending")
	require.Equal(t, statusPending, s.now(t, r.ID).Status)
	_, err = s.svc.Approve(t.Context(), owner(s.a.ID, s.second), r.ID)
	require.NoError(t, err)
	_, err = revoke(s.b.ID, s.b.Owner)
	require.ErrorIs(t, err, apperr.ErrNotFound)
	require.Equal(t, 1, s.members(t, r))

	s.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now() + interval '1 day' WHERE id = $1", s.a.ID)
	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // only held a lock
	_, err = tx.Exec(t.Context(), "SELECT FROM organization WHERE id = $1 FOR NO KEY UPDATE", s.a.ID)
	require.NoError(t, err)
	got, err := revoke(s.a.ID, s.a.Owner)
	require.NoError(t, err)
	assert.Equal(t, s.now(t, r.ID), got)
	assert.Equal(t, "revoked", got.Status)
	assert.Equal(t, &s.second, got.DecidedBy)
	assert.False(t, one[bool](t, s, "SELECT expires_at > now() FROM support_access_request WHERE id = $1", r.ID))
	assert.Zero(t, s.members(t, r))
	events := s.events(t, &s.a.ID)
	assert.Equal(t, event{"support_access.revoke", "user", "support_access_request", r.ID.String(), &s.a.Owner,
		map[string]any{"support_request_id": r.ID.String(), "requester_name": s.name}}, events[len(events)-1])
	_, err = revoke(s.a.ID, s.a.Owner)
	require.ErrorIs(t, err, ErrNotActive, "twice")
}
