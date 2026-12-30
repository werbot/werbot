package modules

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/supportaccess"
	"github.com/werbot/werbot/sdk"
)

const (
	quotasSQL = "SELECT count(*) FROM org_limit WHERE org_id = $1"
	eventsSQL = "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action IN ('org_limit.set', 'msp.child.limit')"
)

// detach is the detachment of a child by whoever runs the server.
func (r *orgsRig) detach(child uuid.UUID) error {
	svc := identity.New(r.pool, r.mails, identity.Config{Logger: slog.New(slog.DiscardHandler)})
	life := orglife.NewLifecycle(r.pool, orglife.NewStores(nil, nil, "disk", http.DefaultClient, nil), nil, nil,
		supportaccess.New(supportaccess.Config{Pool: r.pool, Identity: svc}), slog.New(slog.DiscardHandler))
	_, err := life.Detach(context.Background(), child)
	return err
}

// TestDetachMeetsQuota: a quota that is set before the detachment goes with it. One that
// waits for the detachment is refused, as for an organization of somebody else, and writes
// nothing.
func TestDetachMeetsQuota(t *testing.T) {
	r := newOrgsRig(t)
	ctx := r.admin(t)
	quota := func() error { return r.orgs.SetLimit(ctx, r.c.ID, sdk.LimitActiveHumans, 3) }
	detach := func() error { return r.detach(r.c.ID) }
	require.NoError(t, quota())
	set, detached := dbtest.InOrder(t, r.sys, quota, detach, "SELECT FROM org_limit WHERE org_id = $1 FOR UPDATE", r.c.ID)
	require.NoError(t, set)
	require.NoError(t, detached)
	assert.Zero(t, r.count(t, quotasSQL, r.c.ID))

	r.exec(t, "UPDATE organization SET parent_id = $2 WHERE id = $1", r.c.ID, r.a.ID)
	inChild, inParent := r.count(t, eventsSQL, r.c.ID), r.count(t, eventsSQL, r.a.ID)
	require.Positive(t, inChild, "control")
	detached, set = dbtest.InOrder(t, r.sys, detach, quota, "SELECT FROM org_setting WHERE org_id = $1 FOR UPDATE", r.c.ID)
	require.NoError(t, detached)
	refusal(t, set, connect.CodeNotFound, "organization not found", "after the detachment")
	assert.Zero(t, r.count(t, quotasSQL, r.c.ID))
	assert.Equal(t, []int{inChild, inParent}, []int{r.count(t, eventsSQL, r.c.ID), r.count(t, eventsSQL, r.a.ID)})
	r.untouched(t)
}

// TestDetachMeetsParent: many times a child is detached while two admins of the parent set
// quotas, invite its owner again and list the children. Nothing fails but by a refusal,
// and no organization without a parent keeps a quota of one.
func TestDetachMeetsParent(t *testing.T) {
	r := newOrgsRig(t)
	ctx := r.admin(t)
	var set, detached int
	for round := range 40 {
		child := dbtest.NewChildTenant(t, r.pool, r.a.ID, "x").ID
		var wg sync.WaitGroup
		errs := make([]error, 5)
		for i, call := range []func() error{
			func() error { return r.detach(child) },
			func() error { return r.orgs.SetLimit(ctx, child, sdk.LimitActiveHumans, 3) },
			func() error { return r.orgs.SetLimit(ctx, child, sdk.LimitGatewayPools, 1) },
			func() error { return r.orgs.InviteOwner(ctx, child, "new@example.test") },
			func() error { _, err := r.orgs.Children(ctx, r.a.ID); return err },
		} {
			wg.Go(func() { errs[i] = call() })
		}
		wg.Wait()
		for i, err := range errs {
			require.NotEqual(t, connect.CodeInternal, connect.CodeOf(apperr.ToConnect(err)), "round %d, call %d: %v", round, i, err)
		}
		if errs[0] == nil {
			detached++
			require.Zero(t, r.count(t, quotasSQL, child), "round %d", round)
		}
		if errs[1] == nil {
			set++
		}
	}
	assert.Equal(t, 40, detached, "control: nobody holds the child for a second")
	t.Logf("%d of 40 quotas came first", set)
	r.untouched(t)
}
