package shellclass

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// admin is the eighth class: valid for rules and overrides, never yielded by
// the built-in shell table.
func TestAdminClass(t *testing.T) {
	assert.True(t, Valid(Admin))
	require.Len(t, Classes(), 8)
	assert.True(t, slices.IsSorted(Classes()), "ascending: %v", Classes())
	assert.Equal(t, Classes(), of(Classes()...).list(), "every class has its bit")
	for _, cmd := range []string{"ls -la", "sudo useradd admin", "kubectl delete ns admin"} {
		assert.NotContains(t, mustNew(t).Classify(cmd, ""), Admin, cmd)
	}
	c := mustNew(t, Override{Pattern: "adminctl", Classes: []Class{Admin}})
	assert.Equal(t, []Class{Admin}, c.Classify("adminctl users", ""))
}
