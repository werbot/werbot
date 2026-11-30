package argmask

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestKeys(t *testing.T) {
	got := map[string]any{"password": "p", "command": "ls", "API_Token": "t", "nested": map[string]any{"ssh_key": "k", "n": 1.0},
		"list": []any{map[string]any{"secret": "s"}}}
	Keys(got)
	assert.Equal(t, map[string]any{"password": "[masked]", "command": "ls", "API_Token": "[masked]",
		"nested": map[string]any{"ssh_key": "[masked]", "n": 1.0}, "list": []any{map[string]any{"secret": "[masked]"}}}, got)
}
