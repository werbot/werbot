package access_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// storedTicket returns approval.ticket of id and whether the audit data of
// its access.request.create carries a ticket, with the value.
func storedTicket(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) (column *string, audited bool, data string) {
	t.Helper()
	require.NoError(t, pool.QueryRow(bg, "SELECT ticket FROM approval WHERE id = $1", id).Scan(&column))
	require.NoError(t, pool.QueryRow(bg, `SELECT data ? 'ticket', coalesce(data->>'ticket', '') FROM audit_event
		WHERE action = 'access.request.create' AND target_id = $1`, id.String()).Scan(&audited, &data))
	return column, audited, data
}

func TestCreateRequestStoresTicket(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	auto := dbtest.Resource(t, pool, f.OrgID, "db", nil)
	f.ApprovalPolicy(t, pool, "auto", access.ModeAuto, onResource(auto), allUsers, noOne)
	p := f.Principal(f.MemberID)

	for name, c := range map[string]struct {
		resource     uuid.UUID
		ticket, want string
		status       string
	}{
		"pending with ticket": {f.ResourceID, " OPS-12 ", "OPS-12", access.StatusPending},
		"auto with ticket":    {auto, "CHG0030001", "CHG0030001", access.StatusApproved},
	} {
		t.Run(name, func(t *testing.T) {
			a, err := svc.CreateRequest(bg, p, access.CreateRequestInput{ResourceID: &c.resource, Reason: "x", Ticket: c.ticket})
			require.NoError(t, err)
			assert.Equal(t, c.status, a.Status)
			assert.Equal(t, c.want, a.Ticket)
			column, audited, data := storedTicket(t, pool, a.ID)
			require.NotNil(t, column)
			assert.Equal(t, c.want, *column)
			assert.True(t, audited)
			assert.Equal(t, c.want, data)
		})
	}
	t.Run("no ticket", func(t *testing.T) {
		a, err := svc.CreateRequest(bg, p, access.CreateRequestInput{ResourceID: &f.ResourceID, Reason: "x", Ticket: " \t"})
		require.NoError(t, err)
		assert.Empty(t, a.Ticket)
		column, audited, _ := storedTicket(t, pool, a.ID)
		assert.Nil(t, column, "an empty ticket is stored as NULL")
		assert.False(t, audited, "audit data has no ticket when none is set")
	})
}

func TestCreateRequestTicketValidation(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	p := f.Principal(f.MemberID)
	count := func() (n int) {
		require.NoError(t, pool.QueryRow(bg, "SELECT count(*) FROM approval").Scan(&n))
		return n
	}

	_, err := svc.CreateRequest(bg, p, access.CreateRequestInput{ResourceID: &f.ResourceID, Reason: "x", Ticket: "OPS-12"})
	require.NoError(t, err, "positive control: a valid key is accepted")
	require.Equal(t, 1, count())

	for name, key := range map[string]string{
		"space":            "OPS 12",
		"path":             "../x",
		"leading digit":    "1-2",
		"no digits":        "OPS-",
		"double separator": "OPS--12",
		"too long":         strings.Repeat("A", 64) + "1",
		"trailing chars":   "OPS-12x",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := svc.CreateRequest(bg, p, access.CreateRequestInput{ResourceID: &f.ResourceID, Reason: "x", Ticket: key})
			require.ErrorIs(t, err, apperr.ErrInvalidArgument)
			assert.ErrorContains(t, err, "invalid ticket key")
			assert.Equal(t, 1, count(), "a refused request stores no approval")
		})
	}
}
