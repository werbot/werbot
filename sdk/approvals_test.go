package sdk

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidRuleName(t *testing.T) {
	for _, name := range []string{"chain", "n_of_m2", "a", "a" + strings.Repeat("b", 31)} {
		assert.True(t, ValidRuleName(name), name)
	}
	for _, name := range []string{"", "Chain", "1x", "_x", "n-of-m", "chain\n", "core", "a" + strings.Repeat("b", 32)} {
		assert.False(t, ValidRuleName(name), name)
	}
}
