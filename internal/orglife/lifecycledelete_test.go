package orglife

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk/recordings"
)

const month = 30 * 24 * time.Hour

const (
	refusedHeld   = "organization has an active legal hold: release it in the Enterprise edition first, an expired license is enough: failed precondition"
	refusedUnread = "the legal holds cannot be read, try again later: unavailable"
)

// ways are the two deletions of A.
func (r *lifeRig) ways(t *testing.T) map[string]func() (time.Time, error) {
	return map[string]func() (time.Time, error){
		"owner":          func() (time.Time, error) { return r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name) },
		"instance admin": func() (time.Time, error) { return r.life.DeleteByAdmin(t.Context(), r.admin, r.a.ID) },
	}
}

// refused checks that each way to delete A answers text and changes nothing.
func (r *lifeRig) refused(t *testing.T, text, why string) {
	t.Helper()
	before := r.row(t, r.a.ID)
	for name, del := range r.ways(t) {
		r.looks = 0
		_, err := del()
		assert.EqualError(t, err, text, "%s: %s", why, name)
		assert.Equal(t, before, r.row(t, r.a.ID), "%s: %s", why, name)
	}
}

// deletes checks that each way deletes A for a time, and makes A active again.
func (r *lifeRig) deletes(t *testing.T, wait time.Duration, why string) {
	t.Helper()
	for name, del := range r.ways(t) {
		r.looks = 0
		purgeAfter, err := del()
		require.NoError(t, err, "%s: %s", why, name)
		assert.WithinDuration(t, time.Now().Add(wait), purgeAfter, time.Minute, "%s: %s", why, name)
		assert.WithinDuration(t, purgeAfter, one[time.Time](t, r.rig, "SELECT purge_after FROM organization WHERE id = $1", r.a.ID), 0)
		require.NoError(t, r.life.Resume(t.Context(), r.admin, r.a.ID))
	}
}

// TestLifecycleDelete: an owner deletes the active organization, an instance
// admin also a suspended one. Everybody is signed out of A, both channels tell the
// servers and the journals have it. B stays as it is.
func TestLifecycleDelete(t *testing.T) {
	r := newLifeRig(t)
	ofB, id := r.row(t, r.b.ID), r.a.ID.String()
	both := []string{"werbot_org_changed " + id, "werbot_org_state_changed " + id}
	assert.Equal(t, both, r.notified(t, func() {
		_, err := r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
		require.NoError(t, err)
	}))
	assert.Equal(t, "pending_deletion | t | "+r.a.Owner.String()+" | f | 0 | organization.delete", r.row(t, r.a.ID), "the installation has no event")
	assert.Equal(t, "user "+r.a.Owner.String()+" organization "+id+" {} t", r.event(t, "organization.delete"))
	r.refused(t, refusedPending, "deleted before")

	require.NoError(t, r.life.Resume(t.Context(), r.admin, r.a.ID))
	r.signIn(t, r.a)
	_, err := r.life.DeleteByAdmin(t.Context(), r.admin, r.a.ID)
	require.NoError(t, err, "an active one")
	assert.Contains(t, r.row(t, r.a.ID), "pending_deletion | t | f | 0 |", "deleted_by is NULL")
	require.NoError(t, r.life.Resume(t.Context(), r.admin, r.a.ID))

	require.NoError(t, r.life.Suspend(t.Context(), r.admin, r.a.ID))
	_, err = r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
	require.EqualError(t, err, refusedSuspended, "an owner would get out of the suspension")
	assert.Equal(t, both, r.notified(t, func() {
		_, err := r.life.DeleteByAdmin(t.Context(), r.admin, r.a.ID)
		require.NoError(t, err)
	}))
	assert.Contains(t, r.row(t, r.a.ID), "pending_deletion | t | f | 0 |")
	assert.Equal(t, "system organization "+id+` {"by": "instance_admin"} t`, r.event(t, "organization.delete"))
	assert.Equal(t, "user "+r.b.Owner.String()+" organization "+id+` {"name": "`+r.a.Name+`", "org_id": "`+id+`"} t`, r.event(t, "instance.org.delete"))
	assert.Equal(t, ofB, r.row(t, r.b.ID))
}

// TestDeleteOrganizationConfirmName: an owner types the exact name.
func TestDeleteOrganizationConfirmName(t *testing.T) {
	r := newLifeRig(t)
	before := r.row(t, r.a.ID)
	for _, name := range []string{"", r.b.Name, r.a.Name + " ", "A" + r.a.Name[1:], r.a.ID.String()} {
		_, err := r.life.Delete(t.Context(), ownerOf(r.a), name)
		assert.EqualError(t, err, "type the organization name to confirm: invalid argument", name)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(apperr.ToConnect(err)))
	}
	assert.Equal(t, before, r.row(t, r.a.ID))
	r.deletes(t, month, "control")
}

// TestDeleteBlockedByLegalHold: a hold of A forbids its deletion, also one that
// appears between the two looks, and so do holds that cannot be read; the answer
// has no word of the cause, which the log has. A hold of B alone forbids nothing.
func TestDeleteBlockedByLegalHold(t *testing.T) {
	r := newLifeRig(t)
	held := func(org uuid.UUID) []recordings.Window {
		return []recordings.Window{{OrgID: org, To: time.Now().Add(-time.Hour)}}
	}
	const text, unread = refusedHeld, refusedUnread

	r.holds = func(int) ([]recordings.Window, error) { return held(r.b.ID), nil }
	r.deletes(t, month, "control: a hold of B")
	assert.Equal(t, 2, r.looks, "before the transaction and in it")
	r.holds = func(look int) ([]recordings.Window, error) {
		_, err := r.sys.Exec(t.Context(), "SELECT FROM organization WHERE id = $1 FOR UPDATE NOWAIT", r.a.ID)
		if look == 1 {
			return nil, err
		}
		assert.ErrorContains(t, err, "55P03", "the second look is made with A locked")
		return nil, nil
	}
	r.deletes(t, month, "control: no hold")
	for _, tc := range []struct {
		name, want string
		holds      func(look int) ([]recordings.Window, error)
	}{
		{"of A", text, func(int) ([]recordings.Window, error) { return append(held(r.b.ID), held(r.a.ID)...), nil }},
		{"of every organization", text, func(int) ([]recordings.Window, error) { return held(uuid.Nil), nil }},
		{"set between the looks", text, func(look int) ([]recordings.Window, error) {
			if look == 1 {
				return nil, nil
			}
			return held(r.a.ID), nil
		}},
		{"unread", unread, func(int) ([]recordings.Window, error) { return nil, errors.New("dial db.internal") }},
		{"unread the second time", unread, func(look int) ([]recordings.Window, error) {
			if look == 1 {
				return nil, nil
			}
			return nil, errors.New("dial db.internal")
		}},
	} {
		r.holds = tc.holds
		r.refused(t, tc.want, tc.name)
	}
	assert.Contains(t, r.log.String(), "dial db.internal")
}

// TestDeleteHoldsHang: holds that do not answer end the deletion, and only one
// deletion of a server at a time keeps a connection while it waits for them.
func TestDeleteHoldsHang(t *testing.T) {
	r := newLifeRig(t)
	hang, calls := true, make(chan struct{}, 10)
	r.life.holds = func(ctx context.Context) ([]recordings.Window, error) {
		calls <- struct{}{}
		if !hang {
			return nil, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	r.life.holdsWait = 100 * time.Millisecond
	r.refused(t, refusedUnread, "no answer")

	hang = false
	r.life.deleting <- struct{}{} // another deletion
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	idle := r.pool.Stat().AcquireCount()
	_, err := r.life.Delete(ctx, ownerOf(r.a), r.a.Name)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, idle+1, r.pool.Stat().AcquireCount(), "one for the look at the table before; it waits without a connection")
	<-r.life.deleting
	r.deletes(t, month, "control")
}

// TestDeleteBlockedBySigningKey: the organization whose key store holds the
// signing key of the installation stays; B's signing key does not count for A.
func TestDeleteBlockedBySigningKey(t *testing.T) {
	r := newLifeRig(t)
	r.exec(t, `INSERT INTO oauth_signing_key (id, org_id, key_store, key_ref, public_jwk) VALUES (1, $1, 'kms', 'k', '{}')`, r.b.ID)
	r.deletes(t, month, "control: the key is in a store of B")
	r.exec(t, "UPDATE oauth_signing_key SET org_id = $1", r.a.ID)
	r.refused(t, "organization holds the installation signing key; rotate it to built-in keys first: failed precondition", "a key of A")
}

// TestLifecycleLocksAccountFirst: while the account of the caller is being deleted, no
// change of the state holds the organization, which that deletion can wait for. Only the
// deletion by an owner needs the account, because deleted_by refers to it: it waits and
// is refused, when the account is gone.
func TestLifecycleLocksAccountFirst(t *testing.T) {
	r := newLifeRig(t)
	r.exec(t, "UPDATE membership SET role = 'owner' WHERE org_id = $1 AND user_id = $2", r.a.ID, r.a.Admin)
	for _, c := range []struct {
		name string
		do   func() error
	}{
		{"suspend", func() error { return r.life.Suspend(t.Context(), r.admin, r.a.ID) }},
		{"block", func() error { return r.life.Block(t.Context(), r.admin, r.a.ID) }},
		{"resume", func() error { return r.life.Resume(t.Context(), r.admin, r.a.ID) }},
		{"delete by admin", func() error { _, err := r.life.DeleteByAdmin(t.Context(), r.admin, r.a.ID); return err }},
		{"restore", func() error {
			r.pending(t, r.a.ID, &r.a.Admin)
			return r.life.Restore(t.Context(), ownerOf(r.a))
		}},
		{"delete", func() error { _, err := r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name); return err }},
	} {
		tx, err := r.sys.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
		_, err = tx.Exec(t.Context(), "SELECT FROM users WHERE id IN ($1, $2) FOR UPDATE", r.a.Owner, r.admin.UserID) // as DeleteUser begins
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { done <- c.do() }()
		if c.name != "delete" {
			require.NoError(t, <-done, c.name)
			require.NoError(t, tx.Rollback(t.Context()))
			continue
		}
		r.waitLock(t, 1)
		_, err = tx.Exec(t.Context(), "SELECT FROM organization WHERE id = $1 FOR UPDATE NOWAIT", r.a.ID)
		require.NoError(t, err, "the organization is free")
		_, err = tx.Exec(t.Context(), "DELETE FROM users WHERE id = $1", r.a.Owner)
		require.NoError(t, err)
		require.NoError(t, tx.Commit(t.Context()))
		require.EqualError(t, <-done, "permission denied")
	}
}
