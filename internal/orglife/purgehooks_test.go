package orglife

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk/recordings"
)

// TestPurgeHooks: a purge calls the hooks of all modules in their order before it
// deletes anything, also when one fails, and waits for that one as long as
// HookRetryFor, told once a day. Once all are done, none is called again. When the time is
// over it goes on without it and says so once for each module, in the journal too.
func TestPurgeHooks(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	r.exec(t, "UPDATE recording SET store = 'fs' WHERE org_id = $1", r.a.ID) // the purge stops once more, after the hooks
	broken := errors.New("broken")
	var called []string
	var lastCall float64
	hook := func(module string, err *error) purgeTestHook {
		return purgeTestHook{module: module, do: func(ctx context.Context, org uuid.UUID) error {
			called = append(called, module)
			end, ok := ctx.Deadline()
			assert.True(t, ok && time.Until(end) <= HookTimeout)
			assert.Equal(t, r.a.ID, org)
			assert.Equal(t, 6, r.ofA(), "the objects are there")
			assert.Equal(t, 1, r.rig.named(t, r.a.ID)["org_key"], "the key is there")
			return *err
		}}
	}
	var fine error
	r.hooks = []purgeTestHook{hook("a", &fine), hook("b", &broken), hook("b", &broken), hook("c", &fine), hook("c", &fine)}
	all := []string{"a", "b", "b", "c", "c"}
	run := func(wantCalled []string, want ...string) {
		t.Helper()
		called = nil
		require.False(t, r.run(t))
		assert.Equal(t, wantCalled, called)
		assert.Equal(t, append([]string{}, want...), r.events(t))
	}

	run(all, blocked+"module_hook")
	assert.True(t, r.begun(t), "the organization does not come back from here")
	assert.Contains(t, r.log.String(), `module \"b\": broken`)
	run(all)
	r.fails(t, HookRetryFor-2*time.Hour)
	r.events(t)
	run(all) // told in one of the runs before
	assert.Equal(t, 6, r.ofA(), "two hours before the end")
	r.later(t, 2*time.Hour)

	r.looks, lastCall = 100, 103.0 // two looks of the begin, one before the hooks
	run(all, "organization.purge_hook_failed b", blocked+"former_storage")
	assert.Zero(t, r.ofA())
	run(nil)
	r.abandon(t, "fs")
	require.False(t, r.run(t))
	assert.True(t, r.gone(t))
	data := r.purged(t)
	assert.Equal(t, map[string]any{"a": map[string]any{"0": lastCall}, "b": map[string]any{"1": lastCall, "2": lastCall},
		"c": map[string]any{"3": lastCall, "4": lastCall}}, data["modules_left"])
	assert.Equal(t, []any{[]any{"b"}, false}, []any{data["hooks_failed"], data["modules_left_complete"]})
}

// TestPurgeHookHangs: a hook that does not end is left alone after its time, and the
// next one gets its own.
func TestPurgeHookHangs(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	forever, next := make(chan struct{}), 0
	defer close(forever)
	r.hooks = []purgeTestHook{{module: "a", limit: 50 * time.Millisecond, do: func(context.Context, uuid.UUID) error { <-forever; return nil }},
		{module: "b", do: func(ctx context.Context, _ uuid.UUID) error { next++; return ctx.Err() }}}
	begun := time.Now()
	require.False(t, r.run(t))
	assert.Less(t, time.Since(begun), 10*time.Second)
	assert.Equal(t, 1, next)
	assert.Equal(t, []string{blocked + "module_hook"}, r.events(t))
	assert.Equal(t, 6, r.ofA())
	data := one[map[string]any](t, r.rig, "SELECT purge_report FROM organization WHERE id = $1", r.a.ID)
	assert.Equal(t, false, data["hooks_done"])
	assert.Equal(t, []string{"a"}, slices.Collect(maps.Keys(data["hooks_failing"].(map[string]any))))

	r.hooks = r.hooks[1:]
	require.False(t, r.run(t))
	r.requirePurged(t)
}

// TestPurgeHookWaitsFromItsFailure: the time to wait for a hook counts from its first
// failure: neither a server that begins a purge weeks late nor a storage that stops a purge
// for weeks before any hook is called takes something of it.
func TestPurgeHookWaitsFromItsFailure(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	r.exec(t, "UPDATE organization SET purge_after = now() - interval '30 days' WHERE id = $1", r.a.ID)
	r.hooks = []purgeTestHook{{module: "a", do: func(context.Context, uuid.UUID) error { return errors.New("broken") }}}
	r.holds = func(look int) ([]recordings.Window, error) {
		if look > 2 {
			return nil, errors.New("no answer") // before the first hook
		}
		return nil, nil
	}
	require.False(t, r.run(t))
	require.True(t, r.begun(t))
	require.Equal(t, []string{blocked + "legal_holds_unreadable"}, r.events(t))
	r.later(t, 2*HookRetryFor)
	r.holds = nil
	require.False(t, r.run(t))
	require.False(t, r.run(t))
	assert.Equal(t, []string{blocked + "module_hook"}, r.events(t))
	assert.Equal(t, 6, r.ofA())
}
