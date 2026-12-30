package access

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/sdk"
)

// funcContext is a policy context provider that runs fn.
type funcContext struct {
	name string
	fn   func(ctx context.Context) (map[string]any, error)
}

func (c funcContext) Name() string         { return c.name }
func (c funcContext) Feature() sdk.Feature { return sdk.FeatureAIAssistant }
func (c funcContext) Approval(ctx context.Context, _ sdk.Approval) (map[string]any, error) {
	return c.fn(ctx)
}

// TestContextAttrsTimeout: each provider gets exactly
// sdk.PolicyContextTimeout; one that waits it out, answers after it or
// panics is counted and gives nothing, and the next one still runs.
func TestContextAttrsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var waited, late time.Duration
		failed := map[string]int{}
		pc := func(name string, fn func(ctx context.Context) (map[string]any, error)) policyContext {
			return policyContext{pc: funcContext{name, fn}, active: func(context.Context, uuid.UUID) bool { return true }, failed: func() { failed[name]++ }}
		}
		start := time.Now()
		got := contextAttrs(t.Context(), []policyContext{
			pc("waits", func(ctx context.Context) (map[string]any, error) {
				<-ctx.Done()
				waited = time.Since(start)
				return nil, ctx.Err()
			}),
			pc("late", func(context.Context) (map[string]any, error) {
				begin := time.Now()
				time.Sleep(sdk.PolicyContextTimeout + time.Second)
				late = time.Since(begin)
				return map[string]any{"risk": 90}, nil
			}),
			pc("panics", func(context.Context) (map[string]any, error) { panic("provider bug") }),
			pc("answers", func(context.Context) (map[string]any, error) { return map[string]any{"risk": 5}, nil }),
		}, sdk.Approval{})
		assert.Equal(t, sdk.PolicyContextTimeout, waited)
		assert.Equal(t, sdk.PolicyContextTimeout+time.Second, late)
		assert.Equal(t, map[string]any{"risk": int64(5)}, got, "only the provider that answered in time")
		assert.Equal(t, map[string]int{"waits": 1, "late": 1, "panics": 1}, failed)
	})
}

// TestContextValue: only risk, a Long of 0–100, is taken.
func TestContextValue(t *testing.T) {
	for _, v := range []any{0, int64(100), 42} {
		_, ok := contextValue("risk", v)
		assert.True(t, ok, v)
	}
	for name, kv := range map[string][2]any{
		"above": {"risk", 101}, "below": {"risk", -1}, "string": {"risk", "10"}, "float": {"risk", 1.5},
		"int32": {"risk", int32(10)}, "unknown key": {"other", 10},
	} {
		_, ok := contextValue(kv[0].(string), kv[1])
		assert.False(t, ok, name)
	}
}
