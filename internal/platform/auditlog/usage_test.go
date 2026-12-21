package auditlog_test

import (
	"context"
	"maps"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// active is the usage of org today: subject to kind.
func active(t *testing.T, sys *pgxpool.Pool, org uuid.UUID) map[uuid.UUID]string {
	t.Helper()
	rows, err := sys.Query(t.Context(), "SELECT subject_id, kind FROM usage_daily WHERE org_id = $1", org)
	require.NoError(t, err)
	out := map[uuid.UUID]string{}
	var id uuid.UUID
	var kind string
	_, err = pgx.ForEachRow(rows, []any{&id, &kind}, func() error { out[id] = kind; return nil })
	require.NoError(t, err)
	return out
}

// TestWriteRecordsUsage: the person or the agent that acts becomes active in
// the organization of the event; who only appears in it does not. Every case
// follows an event of the admin, which counts.
func TestWriteRecordsUsage(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	stranger := dbtest.NewTenant(t, pool, "stranger").Owner
	agent2 := uuid.New()
	run := func(ctx context.Context, tn dbtest.Tenant) context.Context {
		return principal.With(ctx, principal.Principal{UserID: tn.Owner, OrgID: tn.ID, AgentID: &tn.Agent, RunID: &tn.AgentRun})
	}
	type tenant = dbtest.Tenant
	for name, c := range map[string]struct {
		event func(tn tenant, e *auditlog.Event)
		ctx   func(context.Context, tenant) context.Context
		want  func(tn tenant) map[uuid.UUID]string
	}{
		"person": {want: func(tn tenant) map[uuid.UUID]string { return map[uuid.UUID]string{tn.Owner: "human"} }},
		"agent of the caller, not its sponsor": {ctx: run,
			want: func(tn tenant) map[uuid.UUID]string { return map[uuid.UUID]string{tn.Agent: "agent"} }},
		"agent of the event before the caller's": {ctx: run,
			event: func(_ tenant, e *auditlog.Event) { e.ActorAgentID = &agent2 },
			want:  func(tenant) map[uuid.UUID]string { return map[uuid.UUID]string{agent2: "agent"} }},
		"system":              {event: func(_ tenant, e *auditlog.Event) { e.ActorKind, e.ActorUserID = "system", nil }},
		"gateway":             {event: func(_ tenant, e *auditlog.Event) { e.ActorKind = "gateway" }},
		"gateway for a run":   {ctx: run, event: func(tn tenant, e *auditlog.Event) { e.ActorKind, e.ActorAgentID = "gateway", &tn.Agent }},
		"no organization":     {event: func(_ tenant, e *auditlog.Event) { e.OrgID = nil }},
		"no person":           {event: func(_ tenant, e *auditlog.Event) { e.ActorUserID = nil }},
		"support access":      {event: func(_ tenant, e *auditlog.Event) { e.Data = map[string]any{"support_request_id": "r"} }},
		"failed MFA":          {event: func(_ tenant, e *auditlog.Event) { e.Action = "auth.mfa.fail" }},
		"password reset link": {event: func(_ tenant, e *auditlog.Event) { e.Action = "auth.password_reset_request" }},
		"password reset":      {event: func(_ tenant, e *auditlog.Event) { e.Action = "auth.password_reset" }},
		"not a member":        {event: func(_ tenant, e *auditlog.Event) { e.ActorUserID = &stranger }},
	} {
		t.Run(name, func(t *testing.T) {
			tn := dbtest.NewTenant(t, pool, "a")
			ctx := t.Context()
			e := auditlog.Event{OrgID: &tn.ID, ActorUserID: &tn.Owner, ActorKind: "user", Action: "x.y"}
			control := e
			control.ActorUserID = &tn.Admin
			if c.event != nil {
				c.event(tn, &e)
			}
			require.NoError(t, dbx.System(ctx, pool, dbx.ReasonSetup, func(tx pgx.Tx) error {
				require.NoError(t, auditlog.Write(ctx, tx, control))
				if c.ctx != nil {
					ctx = c.ctx(ctx, tn)
				}
				return auditlog.Write(ctx, tx, e)
			}))
			want := map[uuid.UUID]string{tn.Admin: "human"}
			if c.want != nil {
				maps.Copy(want, c.want(tn))
			}
			assert.Equal(t, want, active(t, sys, tn.ID))
		})
	}
}

// TestWriteOpenTransactions: transactions that write events of the same
// people in opposite order never wait for each other, whatever way they were
// opened, and every person ends up with a row.
func TestWriteOpenTransactions(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	tn := dbtest.NewTenant(t, pool, "a")
	ctx := t.Context()
	write := func(tx pgx.Tx, user uuid.UUID) {
		t.Helper()
		_, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '1s'")
		require.NoError(t, err)
		require.NoError(t, auditlog.Write(ctx, tx, auditlog.Event{OrgID: &tn.ID, ActorUserID: &user, ActorKind: "user", Action: "x.y"}))
	}
	require.NoError(t, dbx.InOrg(ctx, pool, tn.ID, tn.Owner, func(app pgx.Tx) error {
		return dbx.System(ctx, pool, dbx.ReasonSetup, func(system pgx.Tx) error {
			write(app, tn.Owner)
			write(system, tn.Admin)
			write(app, tn.Admin)
			write(system, tn.Owner)
			return nil
		})
	}))
	assert.Equal(t, map[uuid.UUID]string{tn.Owner: "human", tn.Admin: "human"}, active(t, sys, tn.ID))
}

// TestWriteFailsWithoutUsage: an event whose actor cannot be counted is not
// written either.
func TestWriteFailsWithoutUsage(t *testing.T) {
	pool, _ := dbtest.New(t)
	tn := dbtest.NewTenant(t, pool, "a")
	write := func() error {
		return dbx.InOrg(t.Context(), pool, tn.ID, tn.Owner, func(tx pgx.Tx) error {
			return auditlog.Write(t.Context(), tx, auditlog.Event{OrgID: &tn.ID, ActorUserID: &tn.Owner, ActorKind: "user", Action: "x.y"})
		})
	}
	require.NoError(t, write(), "control")
	_, err := dbtest.OwnerPool(t, pool).Exec(t.Context(), "DROP TABLE usage_daily")
	require.NoError(t, err)
	require.ErrorContains(t, write(), "usage: record")
}
