package orglife

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBlockTransitions: an active and a suspended organization can be blocked, and a blocked
// one suspended, made active or deleted, by an instance admin alone. The same state twice, a
// deletion that waits and a purge are refused, and nothing changes then. B stays as it is.
func TestBlockTransitions(t *testing.T) {
	r := newLifeRig(t)
	ofB, a := r.row(t, r.b.ID), r.a.ID
	ops := map[string]func() error{
		"block":   func() error { return r.life.Block(t.Context(), r.admin, a) },
		"suspend": func() error { return r.life.Suspend(t.Context(), r.admin, a) },
		"resume":  func() error { return r.life.Resume(t.Context(), r.admin, a) },
		"delete":  func() error { _, err := r.life.DeleteByAdmin(t.Context(), r.admin, a); return err },
	}
	const active = "organization is active: failed precondition"
	for from, c := range map[string]map[string]string{ // the new state, or the refusal
		"active":           {"block": "blocked", "suspend": "suspended", "resume": active, "delete": "pending_deletion"},
		"suspended":        {"block": "blocked", "suspend": refusedSuspended, "resume": "active", "delete": "pending_deletion"},
		"blocked":          {"block": refusedBlocked, "suspend": "suspended", "resume": "active", "delete": "pending_deletion"},
		"pending_deletion": {"block": refusedPending, "suspend": refusedPending, "resume": "active", "delete": refusedPending},
		"purging":          {"block": refusedPurging, "suspend": refusedPurging, "resume": refusedPurging, "delete": refusedPurging},
	} {
		for op, want := range c {
			r.exec(t, `UPDATE organization SET state = CASE $2 WHEN 'purging' THEN 'pending_deletion' ELSE $2 END, deleted_by = NULL,
				purge_after = CASE WHEN $2 IN ('pending_deletion', 'purging') THEN now() END, purge_started_at = CASE $2 WHEN 'purging' THEN now() END WHERE id = $1`, a, from)
			before := r.row(t, a)
			err := ops[op]()
			if err != nil {
				assert.EqualError(t, err, want, "%s: %s", from, op)
				assert.Equal(t, before, r.row(t, a), "%s: %s", from, op)
				continue
			}
			assert.Equal(t, want, one[string](t, r.rig, "SELECT state FROM organization WHERE id = $1", a), "%s: %s", from, op)
		}
	}
	require.EqualError(t, r.life.Block(t.Context(), r.admin, uuid.New()), "organization not found: not found")
	r.exec(t, "UPDATE organization SET state = 'blocked', purge_after = NULL, purge_started_at = NULL WHERE id = $1", a)
	require.EqualError(t, r.life.Restore(t.Context(), ownerOf(r.a)), "organization is not pending deletion: failed precondition", "an owner")
	_, err := r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
	require.EqualError(t, err, refusedBlocked, "an owner")
	assert.Equal(t, ofB, r.row(t, r.b.ID))
}

// TestBlock: with the block everybody is signed out, the servers are told, and both journals
// have it, that of the installation with who did it. The entries into the children are
// locked before the organization and end before the sign-out; when one of these steps fails,
// nothing has happened. A suspension asks for no entries.
func TestBlock(t *testing.T) {
	r := newLifeRig(t)
	ofB, id := r.row(t, r.b.ID), r.a.ID.String()
	require.Equal(t, "active | f | f | 1", r.row(t, r.a.ID), "control")

	lost := errors.New("lost")
	for _, fail := range []string{"lock entrants", "leave children"} {
		r.support.on = func(_ pgx.Tx, call string) error {
			if call == fail {
				return lost
			}
			return nil
		}
		require.ErrorIs(t, r.life.Block(t.Context(), r.admin, r.a.ID), lost)
		assert.Equal(t, "active | f | f | 1", r.row(t, r.a.ID), fail)
	}
	state := func(tx pgx.Tx) (state string, sessions int) {
		require.NoError(t, tx.QueryRow(t.Context(), "SELECT state, (SELECT count(*) FROM user_session WHERE org_id = $1) FROM organization WHERE id = $1", r.a.ID).Scan(&state, &sessions))
		return state, sessions
	}
	r.support.calls = nil
	r.support.on = func(tx pgx.Tx, call string) error {
		got, sessions := state(tx)
		assert.Equal(t, map[string]string{"lock entrants": "active", "leave children": "blocked"}[call], got)
		assert.Equal(t, 1, sessions, "before the sign-out")
		return nil
	}
	assert.Equal(t, []string{"werbot_org_changed " + id, "werbot_org_state_changed " + id},
		r.notified(t, func() { require.NoError(t, r.life.Block(t.Context(), r.admin, r.a.ID)) }))
	assert.Equal(t, []string{"lock entrants " + id, "leave children " + id}, r.support.calls)
	assert.Equal(t, "blocked | f | f | 0 | organization.block | instance.org.block", r.row(t, r.a.ID))
	assert.Equal(t, `system organization `+id+` {"by": "instance_admin"} f`, r.event(t, "organization.block"))
	assert.Equal(t, `user `+r.b.Owner.String()+` organization `+id+` {"name": "`+r.a.Name+`", "org_id": "`+id+`"} f`, r.event(t, "instance.org.block"))

	r.support.calls = nil
	require.NoError(t, r.life.Suspend(t.Context(), r.admin, r.a.ID))
	assert.Empty(t, r.support.calls)
	assert.Equal(t, ofB, r.row(t, r.b.ID))
}
