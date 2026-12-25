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

func TestSecretKey(t *testing.T) {
	for _, k := range []string{"password", "API_Token", "ssh_key", "ClientSecret"} {
		assert.True(t, SecretKey(k), k)
	}
	for _, k := range []string{"command", "n", "user"} {
		assert.False(t, SecretKey(k), k)
	}
}
