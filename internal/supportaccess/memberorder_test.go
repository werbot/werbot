package supportaccess

import (
	"bytes"
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestOwnerChangesQueueInOneOrder: two changes that saw different owners do not wait for each
// other. The sign-out of a member read low as an owner and waits for low; meanwhile low is an
// admin and is removed, which waits for the sign-out and has no other queue yet.
func TestOwnerChangesQueueInOneOrder(t *testing.T) {
	s := newLossStand(t)
	low, high := s.a.Owner, s.second
	if bytes.Compare(low[:], high[:]) > 0 {
		low, high = high, low
	}
	by := principal.With(context.Background(), owner(s.a.ID, high))
	w := s.newStarterOf(t, low)

	first, freeFirst := s.startHeld(t, w, low)
	<-first
	demoted := s.started(t, func() error { return s.ids.UpdateMemberRole(by, low, principal.RoleAdmin) })
	second, freeSecond := s.startHeld(t, w, low)
	s.waiters(t, 2)
	signedOut := s.started(t, func() error { return changes["signed out"](context.Background(), s, s.a.Member) })
	s.waiters(t, 3)
	require.Equal(t, 1, s.inQueue(t, s.a.ID, uuid.Nil), "the sign-out waits for the other change, and has read the owners")
	require.NoError(t, freeFirst())
	require.NoError(t, <-demoted)
	<-second
	s.waiters(t, 1)
	require.Equal(t, 1, s.inQueue(t, s.a.ID, low), "control: it waits for low as an owner")
	removed := s.started(t, func() error { return s.ids.RemoveMember(by, low) })
	s.waiters(t, 2)
	require.Equal(t, 1, s.inQueue(t, s.a.ID, uuid.Nil), "the removal waits for the sign-out")
	require.NoError(t, freeSecond())
	require.NoError(t, <-signedOut)
	require.NoError(t, <-removed)
}

// TestTwoMembersInOneTransaction: a provider signs out two members in one transaction, and
// between the two the second one is removed, or deletes the account. That waits for the
// provider, also when the id of the member is below that of every owner.
func TestTwoMembersInOneTransaction(t *testing.T) {
	for _, name := range []string{"removed", wholeAccount} {
		t.Run(name, func(t *testing.T) {
			s := newLossStand(t)
			low := s.a.Member
			boss := dbtest.User(t, s.pool, s.a.ID, principal.RoleOwner)
			for bytes.Compare(low[:], boss[:]) > 0 {
				boss = dbtest.User(t, s.pool, s.a.ID, principal.RoleOwner)
			}
			s.exec(t, "UPDATE membership SET role = 'admin' WHERE org_id = $1 AND role = 'owner' AND user_id <> $2", s.a.ID, boss)
			s.a.Owner = boss
			first, second := make(chan struct{}), make(chan struct{})
			goOn := sync.OnceFunc(func() { close(second) })
			t.Cleanup(goOn)
			signedOut := make(chan error, 1)
			go func() {
				signedOut <- s.system(func(tx pgx.Tx) error {
					defer close(first)
					if err := s.ids.RevokeSessions(context.Background(), tx, s.a.ID, s.a.Admin, identity.ReasonIdP); err != nil {
						return err
					}
					first <- struct{}{}
					<-second
					return s.ids.RevokeSessions(context.Background(), tx, s.a.ID, low, identity.ReasonIdP)
				})
			}()
			<-first
			changed := s.started(t, func() error { return changes[name](context.Background(), s, low) })
			assert.Empty(t, changed, "it waits")
			goOn()
			require.NoError(t, <-signedOut)
			require.NoError(t, <-changed)
			assert.Zero(t, one[int](t, s, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2", s.a.ID, low))
		})
	}
}
