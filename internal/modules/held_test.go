package modules

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/sdk"
)

// TestHostHeld: Host.Held asks Config.Held each time; without one the server is
// never held.
func TestHostHeld(t *testing.T) {
	held := true
	h := keepHost(t, Config{Held: func() bool { return held }}, sdk.Module{Name: "t"})
	assert.True(t, h.Held())
	held = false
	assert.False(t, h.Held())
	assert.False(t, keepHost(t, Config{}, sdk.Module{Name: "t"}).Held(), "nil Config.Held")
}
