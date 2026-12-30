package webui

import (
	"testing"

	"github.com/werbot/werbot/internal/platform/httpserver"
)

// SetClientLimits gives slow clients other times for t.
func SetClientLimits(t *testing.T, l httpserver.Limits) {
	old := ClientLimits
	ClientLimits = l
	t.Cleanup(func() { ClientLimits = old })
}
