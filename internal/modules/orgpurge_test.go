package modules

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk"
)

// TestHostOnOrgPurge: the purge calls the hooks of every module by its Name, also
// without a grant, each in the organization that goes; a panic is an error of that
// module, whose value stays out of it. Only Init registers a hook.
func TestHostOnOrgPurge(t *testing.T) {
	org := uuid.New()
	var kept sdk.Host
	var called []string
	var left map[string]any
	hooked := func(name string, hooks ...func() error) sdk.Module {
		return sdk.Module{Name: name, Features: []sdk.Feature{sdk.FeatureSAML}, Init: func(_ context.Context, h sdk.Host) error {
			kept = h
			for _, hook := range hooks {
				h.OnOrgPurge(func(ctx context.Context, got uuid.UUID) (map[string]any, error) {
					in, _ := tenancy.OrgFrom(ctx)
					assert.Equal(t, []uuid.UUID{org, org}, []uuid.UUID{got, in})
					called = append(called, name)
					return left, hook()
				})
			}
			return nil
		}}
	}
	left = map[string]any{"accounts": "2"}
	works := func() error { return nil }
	broken := errors.New("broken")
	h := New(Config{Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{}, Grant: unlicense.fn}, []sdk.Module{
		hooked("c", works), hooked("none"), hooked("b", func() error { return broken }), hooked("d", func() error { panic("secret") }), hooked("a", works, works)})
	require.NoError(t, h.Init(t.Context(), http.NewServeMux(), nil))

	results := map[string][]error{}
	for name, hook := range h.PurgeHooks() {
		found, err := hook(t.Context(), org)
		results[name] = append(results[name], err)
		if name != "d" {
			assert.Equal(t, left, found, "also with an error")
		}
	}
	assert.Equal(t, []string{"a", "a", "b", "c", "d"}, called)
	assert.Equal(t, map[string][]error{"a": {nil, nil}, "b": {broken}, "c": {nil}, "d": {errPurgeHookPanic}}, results)
	for name := range h.PurgeHooks() {
		assert.Equal(t, "a", name)
		break // a caller may stop
	}
	for range (*Host)(nil).PurgeHooks() {
		t.Error("a server without modules has no hook")
	}

	assert.PanicsWithValue(t, "sdk: OnOrgPurge called outside Init", func() {
		kept.OnOrgPurge(func(context.Context, uuid.UUID) (map[string]any, error) { return nil, nil })
	})
	assert.PanicsWithValue(t, "sdk: nil purge hook", func() {
		mod := sdk.Module{Name: "n", Init: func(_ context.Context, h sdk.Host) error { h.OnOrgPurge(nil); return nil }}
		_ = New(Config{Mutating: map[string]bool{}, Grant: unlicense.fn}, []sdk.Module{mod}).Init(t.Context(), http.NewServeMux(), nil)
	})
}

// TestPurgeLeftIsStorable: what a module names as left is copied, and what the database
// could not store is an error of that module, so it never stops a purge where nobody can
// tell whose it is. Whatever passes, jsonb takes.
func TestPurgeLeftIsStorable(t *testing.T) {
	pool, _ := dbtest.New(t)
	var left map[string]any
	var failure error
	h := New(Config{Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{}, Grant: unlicense.fn}, []sdk.Module{{Name: "m",
		Init: func(_ context.Context, h sdk.Host) error {
			h.OnOrgPurge(func(context.Context, uuid.UUID) (map[string]any, error) { return left, failure })
			return nil
		}}})
	require.NoError(t, h.Init(t.Context(), http.NewServeMux(), nil))
	call := func(answer map[string]any) (found map[string]any, err error) {
		left = answer
		for _, hook := range h.PurgeHooks() {
			found, err = hook(t.Context(), uuid.New())
		}
		return found, err
	}
	nested := func(depth int) json.RawMessage {
		return json.RawMessage(strings.Repeat("[", depth) + strings.Repeat("]", depth))
	}
	text := func(size int) map[string]any { return map[string]any{"a": strings.Repeat("x", size-len(`{"a":""}`))} }
	for name, answer := range map[string]map[string]any{
		"no JSON": {"a": make(chan int)}, "too large": text(maxPurgeLeft + 1), "NUL in a value": {"a": []string{"x\x00"}}, "NUL in a key": {"x\x00": 1},
		"NUL after a backslash": {"a": "\\\x00"}, "a number that is too large": {"a": json.RawMessage("1e999")}, "too deep": {"a": nested(maxPurgeDepth)}, "too deep in a key": {"a": map[string]any{"b": nested(maxPurgeDepth - 1)}}, "too deep to read": {"a": nested(20_000)},
	} {
		found, err := call(answer)
		require.Error(t, err, name)
		assert.Empty(t, found, name)
	}
	for name, answer := range map[string]map[string]any{
		"nothing": nil, "the limit": text(maxPurgeLeft), "the letters of a NUL": {"a": `\u0000 and \\u0000`}, "half a character": {"a": json.RawMessage(`"\ud800"`)},
		"no UTF-8": {"a\xff": "\xff"}, "deep": {"a": nested(maxPurgeDepth - 1)}, "a large number": {"a": 1e300},
	} {
		found, err := call(answer)
		require.NoError(t, err, name)
		var stored map[string]any
		require.NoError(t, pool.QueryRow(t.Context(), "SELECT $1::jsonb", found).Scan(&stored), name)
		assert.Equal(t, found, stored, name)
	}

	list := []string{"one"}
	found, err := call(map[string]any{"a": list})
	require.NoError(t, err)
	list[0], left["b"] = "changed", 1
	assert.Equal(t, map[string]any{"a": []any{"one"}}, found, "a copy")
	failure = errors.New("broken")
	_, err = call(map[string]any{"a": "\x00"})
	assert.Equal(t, failure, err, "the error of the module comes first")
}
