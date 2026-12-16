package oidclogin

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNormalizeClaims(t *testing.T) {
	got := normalizeClaims(map[string]any{
		"dept":   "ops",
		"groups": []any{"a", 1, "b"},
		"flag":   true,
		"nested": map[string]any{"k": "v"},
		"empty":  []any{2.0},
	})
	assert.Equal(t, map[string][]string{"dept": {"ops"}, "groups": {"a", "b"}}, got,
		"strings and the strings of lists only")
}
