package orglife

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk/recordings"
)

// failsWith is a hook of module that leaves nothing and answers *err.
func failsWith(module string, err *error) purgeTestHook {
	return purgeTestHook{module: module, do: func(context.Context, uuid.UUID) error { return *err },
		named: func() map[string]any { return nil }}
}

// TestPurgeHoldsHaveNoLimit: the time after which a purge goes on without a module is for
// its hook alone. While the module or the database cannot say whether there is a legal hold,
// or says that there is one, the purge waits, however long the hook has failed, also when
// the hold comes in the run that would go on without the module. The time does not
// run meanwhile: it begins again with the first failure after the hold.
func TestPurgeHoldsHaveNoLimit(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	broken := errors.New("broken")
	r.hooks = []purgeTestHook{failsWith("a", &broken)}
	r.holdsTable(t)
	run := func(want ...string) {
		t.Helper()
		require.False(t, r.run(t))
		require.Equal(t, want, r.events(t))
	}
	run(blocked + "module_hook")
	r.fails(t, HookRetryFor-time.Hour)
	r.later(t, 2*time.Hour)
	r.events(t)
	r.looks = 0
	r.holds = func(look int) ([]recordings.Window, error) {
		if look < 3 { // the two of the begin
			return nil, nil
		}
		return []recordings.Window{{OrgID: r.a.ID}}, nil
	}
	run(blocked + "legal_hold")
	for _, wait := range []struct {
		reason   string
		from, to func()
	}{
		{"legal_holds_unreadable", func() { r.holds = func(int) ([]recordings.Window, error) { return nil, broken } }, func() { r.holds = nil }},
		{"legal_holds_unreadable", func() { r.asOwner(t, unreadableHolds["no right"][0]) }, func() { r.asOwner(t, unreadableHolds["no right"][1]) }},
		{"legal_hold", func() { r.hold(t, r.a.ID) }, func() { r.release(t, r.a.ID) }},
	} {
		wait.from()
		for range 3 {
			r.later(t, 100*day)
			run(blocked + wait.reason)
			assert.Equal(t, 6, r.ofA())
			assert.Equal(t, 1, one[int](t, r.rig, "SELECT count(*) FROM org_key WHERE org_id = $1", r.a.ID))
		}
		wait.to()
	}
	r.later(t, day)
	run(blocked + "module_hook")
	until, err := time.Parse(time.RFC3339, one[string](t, r.rig, `SELECT to_json((purge_report->'hooks_failing'->'a'->>'since')::timestamptz)#>>'{}' FROM organization WHERE id = $1`, r.a.ID))
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now(), until, time.Minute, "the whole time again")
	r.fails(t, HookRetryFor-time.Hour)
	require.False(t, r.run(t))
	require.Equal(t, 6, r.ofA())
	r.later(t, 2*time.Hour)
	r.events(t)
	run("organization.purge_hook_failed a", purgedOrg)
}

// TestPurgeHookFailuresInARow: the time to wait counts for each module from the first of its
// failures in a row, a call that does not end among them. It goes on when the server starts
// again, and a call that works ends it. The purge waits until it is over for every module that
// fails.
func TestPurgeHookFailuresInARow(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	var errA, errB error
	var data map[string]any
	hang, forever := false, make(chan struct{})
	defer close(forever)
	a := failsWith("a", &errA)
	a.do = func(context.Context, uuid.UUID) error {
		if hang {
			<-forever
		}
		return errA
	}
	r.hooks = []purgeTestHook{a, failsWith("b", &errB)}
	run := func(want ...string) {
		t.Helper()
		r.purger = r.newPurger(r.stores) // the server started again
		require.False(t, r.run(t))
		if r.gone(t) {
			data = r.purged(t)
		}
		require.Equal(t, append([]string{}, want...), r.events(t))
	}
	broken := errors.New("broken")
	errA, errB = broken, broken
	run(blocked + "module_hook") // both, day 0
	r.fails(t, 5*day)
	r.events(t)
	errA = nil
	run(blocked + "module_hook") // b
	r.later(t, day)
	hang, r.hooks[0].limit = true, 50*time.Millisecond
	run(blocked + "module_hook") // both, day 6
	r.fails(t, 2*day)
	r.events(t)
	require.False(t, r.run(t)) // day 8: over for b, not for a
	assert.Equal(t, 6, r.ofA())
	r.fails(t, 5*day-time.Hour)
	require.False(t, r.run(t))
	assert.Equal(t, 6, r.ofA())
	r.events(t)
	r.later(t, 2*time.Hour)
	run("organization.purge_hook_failed a", "organization.purge_hook_failed b", purgedOrg) // day 13
	assert.Equal(t, []any{[]any{"a", "b"}, false, map[string]any{}}, []any{data["hooks_failed"], data["modules_left_complete"], data["modules_left"]})
}

// TestPurgeSaysWhichModuleFails: while the purge waits, an operator reads once a day which
// module fails, with what, and until when the purge waits for it. The text of the database
// stays out, whichever module it comes from.
func TestPurgeSaysWhichModuleFails(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	refused := func(code string) error { return &pgconn.PgError{Code: code, Message: "secret " + code} }
	errA, errB, errC := refused("23505"), refused("22P05"), errors.New("no answer from the vendor")
	r.hooks = []purgeTestHook{failsWith("a", &errA), failsWith("b", &errB), failsWith("c", &errC)}
	require.False(t, r.run(t))
	data := one[map[string]any](t, r.rig, "SELECT data FROM audit_event WHERE action = 'organization.purge_blocked'")
	assert.Equal(t, []any{"module_hook", []any{"a", "b", "c"}}, []any{data["reason"], data["modules"]})
	until, err := time.Parse(time.RFC3339, data["waits_until"].(string))
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(HookRetryFor), until, time.Minute)
	for _, part := range []string{`module \"a\": database error 23505`, `module \"b\": database error 22P05`, `module \"c\": no answer from the vendor`,
		"the purge waits until " + until.Format(time.RFC3339) + ", then it goes on without a, b, c"} {
		assert.Contains(t, r.log.String(), part)
	}
	assert.NotContains(t, r.log.String(), "secret")
	require.False(t, r.run(t))
	assert.Equal(t, 1, strings.Count(r.log.String(), "the purge waits until"), "once a day")
	r.later(t, day)
	require.False(t, r.run(t))
	assert.Equal(t, 2, strings.Count(r.log.String(), "the purge waits until"))
}

// TestPurgeKeepsWhatModulesNamed: organization.purged has the last that a module named, with
// an error or before it, and says that this may not be all. A module that works and names
// nothing leaves nothing.
func TestPurgeKeepsWhatModulesNamed(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	answers := map[string]map[string]any{}
	hook := func(module string, err error) purgeTestHook {
		return purgeTestHook{module: module, do: func(context.Context, uuid.UUID) error { return err }, named: func() map[string]any { return answers[module] }}
	}
	r.hooks = []purgeTestHook{hook("a", nil), hook("b", errors.New("broken"))}
	for i, now := range []map[string]map[string]any{
		{"a": {"accounts": "2"}, "b": {"accounts": "3", "keys": "1"}},
		{"a": {"rooms": "1"}, "b": {"accounts": "2"}},
		{},
	} {
		answers = now
		if i == 2 {
			r.fails(t, HookRetryFor-time.Hour)
			r.later(t, 2*time.Hour)
		}
		require.False(t, r.run(t))
	}
	data := r.purged(t)
	assert.Equal(t, map[string]any{"b": map[string]any{"accounts": "2"}}, data["modules_left"])
	assert.Equal(t, false, data["modules_left_complete"])
}

// TestPurgeKeepsTheNewestAnswer: of two hooks of one module one fails and names nothing. What
// it named before stays, under what the other one names now.
func TestPurgeKeepsTheNewestAnswer(t *testing.T) {
	t.Parallel()
	for name, failsFirst := range map[string]bool{"the first fails": true, "the second fails": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPurgerRig(t)
			var works, fails map[string]any
			r.hooks = []purgeTestHook{
				{module: "a", do: func(context.Context, uuid.UUID) error { return nil }, named: func() map[string]any { return works }},
				{module: "a", do: func(context.Context, uuid.UUID) error { return errors.New("broken") }, named: func() map[string]any { return fails }},
			}
			if failsFirst {
				r.hooks[0], r.hooks[1] = r.hooks[1], r.hooks[0]
			}
			works, fails = map[string]any{"accounts": "1"}, map[string]any{"rooms": "3"}
			require.False(t, r.run(t))
			works, fails = map[string]any{"accounts": "2"}, nil
			require.False(t, r.run(t))
			assert.Equal(t, map[string]any{"a": map[string]any{"accounts": "2", "rooms": "3"}},
				one[map[string]any](t, r.rig, "SELECT purge_report->'modules_left' FROM organization WHERE id = $1", r.a.ID))
		})
	}
}

// TestPurgeHookOfStoppedServer: a call that ends because the server stops is no failure of
// the module.
func TestPurgeHookOfStoppedServer(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	r.hooks = []purgeTestHook{{module: "a", do: func(ctx context.Context, _ uuid.UUID) error { stop(); <-ctx.Done(); return ctx.Err() }}}
	_, err := r.purger.Run(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, r.begun(t))
	assert.Empty(t, r.events(t))
	assert.Equal(t, 0, one[int](t, r.rig, `SELECT count(*) FROM organization, jsonb_object_keys(coalesce(nullif(purge_report->'hooks_failing', 'null'), '{}')) WHERE id = $1`, r.a.ID))
}
