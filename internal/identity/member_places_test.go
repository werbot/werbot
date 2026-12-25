package identity

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// takePlace keeps the place of who for changes of members until free.
func (s commonStand) takePlace(t *testing.T, who uuid.UUID) (free func()) {
	t.Helper()
	taken, end, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- s.svc.ChangingMembers(context.Background(), who, func() error { close(taken); <-end; return nil })
	}()
	select {
	case <-taken:
	case err := <-done:
		require.NoError(t, err, "no place")
	}
	return func() { close(end); require.NoError(t, <-done) }
}

// TestChangesTakePlaces: while another change of members of a has its place, each way to
// change one waits without a connection, is refused in its own words, changes nothing in
// a or b, and gets through when the place is free. The link of a recheck is due again. A
// change in b does not wait. So does the deletion of an account wait for one of the same
// person.
func TestChangesTakePlaces(t *testing.T) {
	s := newCommonStand(t, 0)
	s.svc.changes = dbx.NewPlaces(3, 1) // the pool of a test has places for one
	me := principal.Principal{UserID: s.bob, OrgID: s.a.ID, Role: principal.RoleMember}
	mine := principal.With(t.Context(), me)
	ownerB := principal.With(t.Context(), principal.Principal{UserID: s.b.Owner, OrgID: s.b.ID, Role: principal.RoleOwner})
	ways := []struct {
		name    string
		refusal error
		run     func() error
	}{
		{"role", dbx.ErrNoPlace, func() error { return s.svc.UpdateMemberRole(s.owner, s.bob, principal.RoleAdmin) }},
		{"enable", dbx.ErrNoPlace, func() error {
			return s.svc.ReactivateMember(t.Context(), principal.Principal{UserID: s.a.Owner, OrgID: s.a.ID, Role: principal.RoleOwner}, s.bob)
		}},
		{"sign out", ErrNotSignedOut, func() error { return s.svc.RevokeUserSessions(t.Context(), s.a.ID, s.bob, "idp") }},
		{"recheck", ErrNotSignedOut, func() error { return s.svc.RecheckConnectors(t.Context(), time.Hour, 10) }},
		{"remove", errNotRemoved, func() error { return s.svc.RemoveMember(s.owner, s.bob) }},
	}
	account := []struct {
		name    string
		refusal error
		run     func() error
	}{
		{"ask for the deletion", dbx.ErrNoPlace, func() error { return s.svc.RequestAccountDeletion(mine) }},
		{"delete", errNotDeleted, func() error { return s.svc.ConfirmAccountDeletion(mine, "x") }},
	}
	before := []string{s.rows(t, s.a.ID), s.rows(t, s.b.ID)}
	freeA, freeBob := s.takePlace(t, s.a.ID), s.takePlace(t, s.bob)
	taken := s.app.Stat().AcquireCount()
	type answer struct {
		name         string
		refusal, err error
	}
	answers := make(chan answer)
	begin := time.Now()
	for _, w := range append(ways, account...) {
		go func() { answers <- answer{w.name, w.refusal, w.run()} }()
	}
	for range len(ways) + len(account) {
		a := <-answers
		require.ErrorIs(t, a.err, a.refusal, a.name)
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(apperr.ToConnect(a.err)), a.name)
	}
	assert.Less(t, time.Since(begin), 12*time.Second)
	assert.Equal(t, taken, s.app.Stat().AcquireCount(), "nobody took a connection")
	assert.Equal(t, before, []string{s.rows(t, s.a.ID), s.rows(t, s.b.ID)})
	freeBob()

	begin = time.Now()
	require.NoError(t, s.svc.UpdateMemberRole(ownerB, s.b.Member, principal.RoleAdmin), "b")
	assert.Less(t, time.Since(begin), 4*time.Second)
	freeA()
	for _, w := range ways {
		require.NoError(t, w.run(), w.name)
	}
	_, err := s.svc.Membership(t.Context(), s.a.ID, s.bob)
	require.Error(t, err)
}
