package identity

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// ownerLink is the link of a new invitation of alice@example.com to own org.
func (s *limitStand) ownerLink(org uuid.UUID) (raw string) {
	s.t.Helper()
	require.NoError(s.t, asInstance(s.t.Context(), s.svc, func(tx pgx.Tx) (err error) {
		raw, err = issueToken(s.t.Context(), newStore(tx), tokenInvite, tokenClaims{OrgID: &org, Email: "alice@example.com", Role: principal.RoleOwner})
		return err
	}))
	return raw
}

// acceptAs accepts the link as the signed-in caller of ctx.
func (s *limitStand) acceptAs(ctx context.Context, raw string) error {
	_, err := s.svc.AcceptInvite(ctx, AcceptInput{Token: raw}, "test")
	return err
}

// TestReinviteOwnerTogether: of several invitations at once the last one has the only link.
func TestReinviteOwnerTogether(t *testing.T) {
	s := newLimitStand(t)
	other := s.child(s.b, "Child of B")
	s.ownerLink(other)
	for round := range 30 {
		child := s.child(s.a, fmt.Sprintf("Child %d", round))
		s.ownerLink(child)
		sent := len(s.mails.Sent())
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Go(func() { assert.NoError(t, s.reinvite(s.alice, child, fmt.Sprintf("p%d@example.com", i))) })
		}
		wg.Wait()
		require.Equal(t, [2]int{0, 1}, s.membersAndLinks(child), round)
		assert.Len(t, s.mails.Sent(), sent+2)
	}
	assert.Equal(t, [2]int{0, 1}, s.membersAndLinks(other))
}

// TestReinviteOwnerDuringAcceptance: beside the acceptance of the old link there is either a
// member and a refusal, or a new link and a dead old one.
func TestReinviteOwnerDuringAcceptance(t *testing.T) {
	s := newLimitStand(t)
	joined, reinvited := 0, 0
	for round := range 120 {
		child := s.child(s.a, fmt.Sprintf("Child %d", round))
		old := s.ownerLink(child)
		var accepted, invited error
		var wg sync.WaitGroup
		lead := time.Duration(round%17-8) * time.Millisecond // of the acceptance
		wg.Go(func() { time.Sleep(-lead); accepted = s.acceptAs(s.alice, old) })
		wg.Go(func() { time.Sleep(lead); invited = s.reinvite(s.alice, child, "bob@example.com") })
		wg.Wait()
		if accepted == nil {
			joined++
			require.Error(t, invited, round)
			require.True(t, errors.Is(invited, errHasMembers) || apperr.IsBusy(invited), "%d: %v", round, invited)
			require.Equal(t, [2]int{1, 0}, s.membersAndLinks(child), round)
			continue
		}
		reinvited++
		require.NoError(t, invited, round)
		require.EqualError(t, accepted, errInvalidToken.Error(), round)
		require.Equal(t, [2]int{0, 1}, s.membersAndLinks(child), round)
		require.ErrorIs(t, s.acceptAs(s.alice, old), errInvalidToken)
	}
	t.Logf("accepted %d, invited again %d", joined, reinvited)
	assert.NotZero(t, joined)
	assert.NotZero(t, reinvited)
}

// TestReinviteOwnerDoesNotWaitForAcceptance: somebody who is accepting has the token and
// will want the organization, so the invitation gives way at once, and nothing deadlocks.
func TestReinviteOwnerDoesNotWaitForAcceptance(t *testing.T) {
	s := newLimitStand(t)
	s.setLimit(uuid.Nil, 100) // of every organization: the acceptance asks for a place
	child := s.child(s.a, "Child")
	old := s.ownerLink(child)
	accepted, invited := dbtest.InOrder(t, s.pool, func() error { return s.acceptAs(s.alice, old) },
		func() error { return s.reinvite(s.alice, child, "bob@example.com") }, limitLock, child)
	require.NoError(t, accepted)
	require.True(t, apperr.IsBusy(invited), "%v", invited)
	assert.Equal(t, [2]int{1, 0}, s.membersAndLinks(child))
	assert.Empty(t, s.mails.Sent())
	require.ErrorIs(t, s.reinvite(s.alice, child, "bob@example.com"), errHasMembers)
}
