package policy

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// conditionSeeds are the condition texts of the tests below, also the fuzz seeds.
var conditionSeeds = []string{
	"context.risk < 30",
	"context.risk >= 10 && context.risk <= 50",
	"context.rsik < 30",
	`principal.name == "a"`,
	`context.risk < "x"`,
	"true }; permit (principal, action, resource) when { true",
	`@id("x") true`,
	"{a: 1} == {a: 1}",
	"true;",
	"true",
	"context.risk + 9223372036854775807 > 0",
	"",
	"context.risk < 30 // a comment",
}

func TestValidateApprovalCondition(t *testing.T) {
	for _, ok := range []string{"context.risk < 30", "context.risk >= 10 && context.risk <= 50", "true", "context has risk && context.risk < 5"} {
		assert.NoError(t, ValidateApprovalCondition(ok), ok)
	}
	for _, c := range []struct{ name, text, want string }{
		{"misspelled attribute", "context.rsik < 30", "attribute `rsik`"},
		{"principal attribute", `principal.name == "a"`, "attribute `name`"},
		{"wrong type", `context.risk < "x"`, "invalid auto condition"},
		{"not an expression", "risk <", "invalid auto condition"},
		{"comment eats the end", "context.risk < 30 // a comment", "invalid auto condition"},
		{"blank", "   ", "invalid auto condition"},
	} {
		err := ValidateApprovalCondition(c.text)
		require.Error(t, err, c.name)
		assert.ErrorContains(t, err, "invalid auto condition: ", c.name)
		assert.ErrorContains(t, err, c.want, c.name)
		assert.NotErrorIs(t, err, ErrConditionShape, c.name)
	}
	for _, c := range []struct{ name, text string }{
		{"second policy", "true }; permit (principal, action, resource) when { true"},
		{"annotation", `@id("x") true`},
		{"record literal", "{a: 1} == {a: 1}"},
		{"semicolon", "true;"},
		{"empty", ""},
		{"too long", strings.Repeat(" ", 1021) + "true"},
	} {
		assert.ErrorIs(t, ValidateApprovalCondition(c.text), ErrConditionShape, c.name)
	}
	at1024 := strings.Repeat(" ", 1020) + "true"
	assert.NoError(t, ValidateApprovalCondition(at1024), "1024 bytes is the limit")
	assert.EqualError(t, ValidateApprovalCondition(" "+at1024), "auto condition must be a single Cedar expression")
}

func TestEvalApprovalCondition(t *testing.T) {
	const cond = "context.risk < 30"
	assert.True(t, EvalApprovalCondition(cond, map[string]any{"risk": 10}), "control: a low risk approves")
	assert.True(t, EvalApprovalCondition(cond, map[string]any{"risk": int64(29)}), "int64 is a Long")
	for name, attrs := range map[string]map[string]any{
		"at the bound":      {"risk": 30},
		"missing attribute": {},
		"nil attributes":    nil,
		"string risk":       {"risk": "10"},
		"float risk":        {"risk": 1.5},
		"bool risk":         {"risk": true},
		"int32 risk":        {"risk": int32(10)},
	} {
		assert.False(t, EvalApprovalCondition(cond, attrs), name)
	}
	assert.True(t, EvalApprovalCondition("true", nil), "a constant condition approves like mode auto")
	assert.True(t, EvalApprovalCondition(`context.env == "prod" && context.on`, map[string]any{"env": "prod", "on": true}), "strings and bools")
	assert.True(t, EvalApprovalCondition("context.risk > 0", map[string]any{"risk": 1}), "control: the overflow case below is the only change")
	assert.False(t, EvalApprovalCondition("context.risk + 9223372036854775807 > 0", map[string]any{"risk": 1}), "overflow")
	assert.False(t, EvalApprovalCondition("risk <", map[string]any{"risk": 1}), "not an expression")
	assert.True(t, EvalApprovalCondition("true", map[string]any{"risk": 1}), "control: the template itself allows")
	assert.False(t, EvalApprovalCondition("true }; forbid (principal, action, resource) when { true", nil), "a text of two policies is false")
}

// FuzzValidateApprovalCondition: no text panics the validator; a text it
// accepts has the shape it promises and evaluates without a panic.
func FuzzValidateApprovalCondition(f *testing.F) {
	for _, s := range conditionSeeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, cond string) {
		if ValidateApprovalCondition(cond) != nil {
			return
		}
		if len(cond) == 0 || len(cond) > 1024 || strings.ContainsAny(cond, "{};@") {
			t.Fatalf("accepted a text of the wrong shape: %q", cond)
		}
		for _, attrs := range []map[string]any{{}, {"risk": 0}, {"risk": 100}} {
			EvalApprovalCondition(cond, attrs)
		}
	})
}
