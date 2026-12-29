package supportaccess

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
)

// TestMSPWatchesRecordings: an entered admin of the parent opens a recording, whether an
// owner has approved the access or it needed no approval, and the event about the view is
// there before the recording is read. An emergency access of support still opens none.
func TestMSPWatchesRecordings(t *testing.T) {
	m := newMSPStand(t)
	recording := uuid.New()
	views := func(r Request) int {
		return one[int](t, m.stand, `SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'session.replay' AND actor_user_id = $2
			AND target_id = $3 AND data->>'support_request_id' = $4`, m.a.ID, *r.RequestedBy, recording.String(), r.ID.String())
	}
	watch := func(r Request) (status, before int) {
		before = -1
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/recordings/{file}", func(http.ResponseWriter, *http.Request) { before = views(r) })
		h := Gate(mux, nil, func(context.Context, principal.Principal, string) (uuid.UUID, error) { return recording, nil },
			func(context.Context, principal.Principal) (time.Duration, error) { return time.Hour, nil }, m.pool, slog.New(slog.DiscardHandler))
		p := principal.Principal{UserID: *r.RequestedBy, OrgID: r.OrgID, Role: r.Role, SupportRequestID: &r.ID, SessionID: uuid.New()}
		res := httptest.NewRecorder()
		h.ServeHTTP(res, httptest.NewRequestWithContext(principal.With(t.Context(), p), http.MethodGet, "/api/recordings/"+recording.String()+".cast", nil))
		return res.Code, before
	}
	approved, err := m.svc.Approve(t.Context(), owner(m.a.ID, m.a.Owner), m.enter(t).ID)
	require.NoError(t, err)
	m.setAccess(t, "standing")
	standing := m.enter(t, entryBy(m.newTech(t, "Olga", principal.RoleOwner)))
	require.True(t, standing.Standing, "control")
	for _, r := range []Request{approved, standing} {
		status, before := watch(r)
		assert.Equal(t, []int{http.StatusOK, 1}, []int{status, before}, r.mode())
	}
	urgent, err := m.create(m.ask(by(m.newStaff(t, "Sue")), emergency))
	require.NoError(t, err)
	status, before := watch(urgent)
	assert.Equal(t, []int{http.StatusForbidden, -1}, []int{status, before}, "control: an emergency access")
	assert.Zero(t, views(urgent))
}
