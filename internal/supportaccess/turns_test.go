package supportaccess

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestBusyOrganizationDoesNotHoldUpOthers: owners of c, which something keeps busy, deny the
// request of staff again and again, 12 at once. Another organization decides about staff all
// the same, and staff gets an emergency access to a third one.
func TestBusyOrganizationDoesNotHoldUpOthers(t *testing.T) {
	e := newElsewhere(t, (*stand).waiting)
	e.ownPool(t)
	d, third := dbtest.NewTenant(t, e.pool, "d"), dbtest.NewTenant(t, e.pool, "third")
	release := e.hold(t, heldOrg, e.c)
	ctx, stop := context.WithCancel(context.Background())
	var denials sync.WaitGroup
	defer func() { stop(); release(); denials.Wait() }()
	for range 12 {
		denials.Go(func() {
			for ctx.Err() == nil {
				_, _ = e.svc.Deny(ctx, owner(e.c, e.quinn), e.inC.ID)
			}
		})
	}
	e.waiters(t, 1)
	for range 4 {
		r := e.waiting(t, func(in *NewRequest) { in.OrgID = d.ID })
		_, err := e.svc.Deny(t.Context(), owner(d.ID, d.Owner), r.ID)
		require.NoError(t, err)
		assert.Equal(t, "denied", e.now(t, r.ID).Status)
	}
	in := e.ask(emergency)
	in.OrgID = third.ID
	r, err := e.svc.RequestAccess(e.as(e.staff), in)
	require.NoError(t, err)
	assert.Equal(t, statusActive, r.Status)
	assert.Equal(t, statusPending, e.now(t, e.inC.ID).Status, "control: c was busy all the time")
}

// TestEndPassesWaitingRemoval: while the removal of the right waits in the queue of the
// requester, an owner and staff end accesses. They do not stand behind it.
func TestEndPassesWaitingRemoval(t *testing.T) {
	s := newStand(t)
	olaf, c := s.newStaff(t, "Olaf"), dbtest.NewTenant(t, s.pool, "c")
	inA, inC := s.active(t), s.active(t, func(in *NewRequest) { in.OrgID = c.ID })
	release := s.hold(t, "SELECT pg_advisory_xact_lock_shared(1465079120, hashtext($2::uuid::text)) WHERE $1::uuid IS NOT NULL", s.a.ID)
	removal := s.started(t, func() error { return s.removeAdmin(olaf, s.staff) })
	_, err := s.svc.Revoke(t.Context(), owner(s.a.ID, s.a.Owner), inA.ID)
	require.NoError(t, err)
	_, err = s.svc.End(t.Context(), principal.Principal{UserID: s.staff}, inC.ID)
	require.NoError(t, err)
	require.Empty(t, removal, "control: it waits")
	assert.Equal(t, "revoked", s.now(t, inA.ID).Status)
	assert.Equal(t, "ended", s.now(t, inC.ID).Status)
	release()
	require.NoError(t, <-removal)
}
