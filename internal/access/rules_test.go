package access_test

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/sdk"
)

// namedRule is an approval rule that only has a name.
type namedRule string

func (r namedRule) Name() string       { return string(r) }
func (namedRule) Feature() sdk.Feature { return sdk.FeatureApprovalChains }
func (namedRule) Snapshot(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) (json.RawMessage, error) {
	return nil, nil
}

func (namedRule) Evaluate(context.Context, sdk.Approval, json.RawMessage, []sdk.Vote, time.Time) (sdk.Evaluation, error) {
	return sdk.Evaluation{}, nil
}

func (namedRule) Eligible(context.Context, sdk.Approval, json.RawMessage, uuid.UUID) (bool, error) {
	return false, nil
}

// idHook is an approval hook that does nothing; id tells hooks apart.
type idHook struct{ id int }

func (*idHook) OnCreate(context.Context, pgx.Tx, sdk.Approval) error { return nil }

// always is a gate that lets a module value run for every organization.
func always(context.Context, uuid.UUID) bool { return true }

// whenSet is a gate that follows on.
func whenSet(on *atomic.Bool) func(context.Context, uuid.UUID) bool {
	return func(context.Context, uuid.UUID) bool { return on.Load() }
}

func TestAddRuleRegistry(t *testing.T) {
	s := access.New(nil, nil, nil, access.Config{})
	ctx, org := t.Context(), uuid.New()
	active := &atomic.Bool{}
	s.AddRule(namedRule("chain"), whenSet(active))

	_, ok := s.Rule(ctx, org, "chain")
	assert.False(t, ok, "registered but not active")
	active.Store(true)
	r, ok := s.Rule(ctx, org, "chain")
	require.True(t, ok, "positive control: active")
	assert.Equal(t, "chain", r.Name())
	_, ok = s.Rule(ctx, org, "other")
	assert.False(t, ok, "not registered")

	assert.PanicsWithValue(t, `sdk: duplicate approval rule "chain"`, func() { s.AddRule(namedRule("chain"), always) })
	assert.PanicsWithValue(t, `sdk: invalid approval rule name "Bad"`, func() { s.AddRule(namedRule("Bad"), always) })
	assert.PanicsWithValue(t, `sdk: invalid approval rule name "core"`, func() { s.AddRule(namedRule("core"), always) })

	assert.Empty(t, s.ActiveHooks(ctx, org))
	h1, h2, h3 := &idHook{1}, &idHook{2}, &idHook{3}
	s.AddHook(h1, always)
	s.AddHook(h2, whenSet(&atomic.Bool{}))
	s.AddHook(h3, always)
	assert.Equal(t, []sdk.ApprovalHook{h1, h3}, s.ActiveHooks(ctx, org), "active hooks in registration order")
}
