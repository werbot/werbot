package access

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestConditionHolds: EvalCondition decides; without it every condition is
// false (fail-closed, Ruling T3a-dep).
func TestConditionHolds(t *testing.T) {
	attrs := map[string]any{"risk": 10}
	yes := &Service{cfg: Config{EvalCondition: func(string, map[string]any) bool { return true }}}
	assert.True(t, yes.conditionHolds("true", attrs), "control: EvalCondition decides")
	assert.False(t, (&Service{}).conditionHolds("true", attrs), "no EvalCondition: false")
}
