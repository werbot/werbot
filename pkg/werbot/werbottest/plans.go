package werbottest

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/sdk"
)

// PlanMap is a source of organization plans for Options.Plans: the plans set
// in it; every other organization has every feature and no limits. The zero
// value is ready to use.
type PlanMap struct{ m sync.Map } // uuid.UUID to sdk.Plan

// Set sets the plan of orgID in the map. A running server keeps the plan it
// has cached: use Server.SetPlan there.
func (m *PlanMap) Set(orgID uuid.UUID, p sdk.Plan) { m.m.Store(orgID, p) }

// Plan implements sdk.OrgPlans.
func (m *PlanMap) Plan(_ context.Context, orgID uuid.UUID) (sdk.Plan, error) {
	if p, ok := m.m.Load(orgID); ok {
		return p.(sdk.Plan), nil
	}
	return sdk.Plan{Features: sdk.Features(), State: sdk.PlanActive}, nil
}

// markPrefix starts the payloads SetPlan sends after a plan change. The
// server takes such a payload for no organization and logs it.
const markPrefix = "werbottest-sync-"

// markLog is the log of the server: it remembers the markers of SetPlan and
// keeps their lines from w.
type markLog struct {
	w     io.Writer
	marks sync.Map
}

func (l *markLog) Write(p []byte) (int, error) {
	if _, mark, ok := bytes.Cut(p, []byte(markPrefix)); ok && len(mark) >= 36 {
		l.marks.Store(string(mark[:36]), true)
		return len(p), nil
	}
	return l.w.Write(p)
}

// SetPlan sets the plan of orgID in Options.Plans, which must be a *PlanMap,
// and returns once the server answers by it (Host.Grant, Host.Limits); it
// fails the test after 5s. Its gateways get the change with their next
// snapshot, shortly after.
func (s *Server) SetPlan(t testing.TB, orgID uuid.UUID, p sdk.Plan) {
	t.Helper()
	m, ok := s.plans.(*PlanMap)
	require.True(t, ok, "werbottest: SetPlan needs a *PlanMap in Options.Plans")
	m.Set(orgID, p)
	// The server handles notifications one at a time in the order sent: once
	// it logged the marker, it has dropped its plan of orgID.
	mark := uuid.NewString()
	what := "plan of " + orgID.String()
	ctx, cancel := context.WithTimeout(context.Background(), licenseWait) // Pool may have no free connection
	defer cancel()
	waitFor(t, nil, licenseWait, what, func() bool {
		if _, ok := s.log.marks.Load(mark); ok {
			return true
		}
		// sent again until seen: the server may not listen yet
		_, err := s.Pool.Exec(ctx, "SELECT pg_notify($1, $2), pg_notify($1, $3)",
			pgnotify.OrgPlanChanged, orgID.String(), markPrefix+mark)
		require.NoError(t, err, "werbottest: no %s within %s: notify through Server.Pool", what, licenseWait)
		return false
	})
}
