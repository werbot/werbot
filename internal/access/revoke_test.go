package access_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// revokeEvent is the audit event of action on target id.
type revokeEvent struct {
	Actor *uuid.UUID
	Kind  string
	Data  map[string]any
}

func eventOf(t *testing.T, pool *pgxpool.Pool, action string, id uuid.UUID) []revokeEvent {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		"SELECT actor_user_id, actor_kind, data FROM audit_event WHERE action = $1 AND target_id = $2 ORDER BY id", action, id.String())
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (revokeEvent, error) {
		var e revokeEvent
		var raw []byte
		if err := r.Scan(&e.Actor, &e.Kind, &raw); err != nil {
			return e, err
		}
		return e, json.Unmarshal(raw, &e.Data)
	})
	require.NoError(t, err)
	return out
}

func rows(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) (n int) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

// TestRevokeBindingTx: the binding goes, audited access.binding.delete with
// the reason by the actor (user) or the system; another subject's, another
// organization's or a gone binding is ErrNotFound and the tx stays usable.
func TestRevokeBindingTx(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	mine := bind(t, pool, f, "user", f.MemberID, &f.ResourceID, "")
	sys := bind(t, pool, f, "user", f.MemberID, nil, `{"env": "prod"}`)
	b := dbtest.Seed(t, pool)
	foreign := bind(t, pool, b, "user", b.MemberID, &b.ResourceID, "")

	require.NoError(t, inOrg(pool, f.OrgID, func(tx pgx.Tx) error {
		for _, c := range []struct{ subject, id uuid.UUID }{{f.OtherMemberID, mine}, {b.MemberID, foreign}} {
			require.ErrorIs(t, svc.RevokeBindingTx(t.Context(), tx, f.OrgID, c.subject, c.id, nil, "r"), apperr.ErrNotFound)
		}
		return svc.RevokeBindingTx(t.Context(), tx, f.OrgID, f.MemberID, mine, &f.AdminID, "access_review:1")
	}), "the refusals keep the tx usable")
	require.NoError(t, inOrg(pool, f.OrgID, func(tx pgx.Tx) error {
		return svc.RevokeBindingTx(t.Context(), tx, f.OrgID, f.MemberID, sys, nil, "access_review:1:overdue")
	}))

	assert.Zero(t, rows(t, pool, "SELECT count(*) FROM access_binding WHERE id IN ($1, $2)", mine, sys))
	assert.Equal(t, 1, rows(t, pool, "SELECT count(*) FROM access_binding WHERE id = $1", foreign))
	user := eventOf(t, pool, "access.binding.delete", mine)
	require.Len(t, user, 1)
	assert.Equal(t, revokeEvent{Actor: &f.AdminID, Kind: "user", Data: map[string]any{"subject_type": "user",
		"subject_id": f.MemberID.String(), "resource_id": f.ResourceID.String(), "reason": "access_review:1"}}, user[0])
	system := eventOf(t, pool, "access.binding.delete", sys)
	require.Len(t, system, 1)
	assert.Equal(t, revokeEvent{Kind: "system", Data: map[string]any{"subject_type": "user", "subject_id": f.MemberID.String(),
		"label_selector": map[string]any{"env": "prod"}, "reason": "access_review:1:overdue"}}, system[0])

	err := inOrg(pool, f.OrgID, func(tx pgx.Tx) error {
		return svc.RevokeBindingTx(t.Context(), tx, f.OrgID, f.MemberID, mine, nil, "r")
	})
	assert.ErrorIs(t, err, apperr.ErrNotFound, "a gone binding")
}

// TestRevokeGrantTx: the user's unrevoked grant ends, audited
// access.grant.revoke with the reason; another user's, a revoked one and
// another organization's are ErrNotFound and the tx stays usable.
func TestRevokeGrantTx(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	g := f.Grant(t, pool, f.MemberID, f.ResourceID, time.Hour)
	b := dbtest.Seed(t, pool)
	foreign := b.Grant(t, pool, b.MemberID, b.ResourceID, time.Hour)

	require.NoError(t, inOrg(pool, f.OrgID, func(tx pgx.Tx) error {
		require.ErrorIs(t, svc.RevokeGrantTx(t.Context(), tx, f.OrgID, f.OtherMemberID, g, &f.AdminID, "r"), apperr.ErrNotFound)
		require.ErrorIs(t, svc.RevokeGrantTx(t.Context(), tx, f.OrgID, b.MemberID, foreign, &f.AdminID, "r"), apperr.ErrNotFound)
		return svc.RevokeGrantTx(t.Context(), tx, f.OrgID, f.MemberID, g, &f.AdminID, "access_review:1")
	}))

	assert.Equal(t, 1, rows(t, pool, "SELECT count(*) FROM access_grant WHERE id = $1 AND revoked_at IS NOT NULL", g))
	assert.Equal(t, 1, rows(t, pool, "SELECT count(*) FROM access_grant WHERE id = $1 AND revoked_at IS NULL", foreign))
	ev := eventOf(t, pool, "access.grant.revoke", g)
	require.Len(t, ev, 1)
	assert.Equal(t, revokeEvent{Actor: &f.AdminID, Kind: "user", Data: map[string]any{"user_id": f.MemberID.String(),
		"resource_id": f.ResourceID.String(), "reason": "access_review:1"}}, ev[0])

	err := inOrg(pool, f.OrgID, func(tx pgx.Tx) error {
		return svc.RevokeGrantTx(t.Context(), tx, f.OrgID, f.MemberID, g, nil, "r")
	})
	assert.ErrorIs(t, err, apperr.ErrNotFound, "a revoked grant")
	assert.Len(t, eventOf(t, pool, "access.grant.revoke", g), 1)
}
