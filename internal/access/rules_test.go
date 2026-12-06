package access_test

import (
	"context"
	"encoding/json"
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

func TestAddRuleRegistry(t *testing.T) {
	s := access.New(nil, nil, nil, access.Config{})
	always := func() bool { return true }
	active := false
	s.AddRule(namedRule("chain"), func() bool { return active })

	_, ok := s.Rule("chain")
	assert.False(t, ok, "registered but not active")
	active = true
	r, ok := s.Rule("chain")
	require.True(t, ok, "positive control: active")
	assert.Equal(t, "chain", r.Name())
	_, ok = s.Rule("other")
	assert.False(t, ok, "not registered")

	assert.PanicsWithValue(t, `sdk: duplicate approval rule "chain"`, func() { s.AddRule(namedRule("chain"), always) })
	assert.PanicsWithValue(t, `sdk: invalid approval rule name "Bad"`, func() { s.AddRule(namedRule("Bad"), always) })
	assert.PanicsWithValue(t, `sdk: invalid approval rule name "core"`, func() { s.AddRule(namedRule("core"), always) })

	assert.Empty(t, s.ActiveHooks())
	h1, h2, h3 := &idHook{1}, &idHook{2}, &idHook{3}
	s.AddHook(h1, always)
	s.AddHook(h2, func() bool { return false })
	s.AddHook(h3, always)
	assert.Equal(t, []sdk.ApprovalHook{h1, h3}, s.ActiveHooks(), "active hooks in registration order")
}
