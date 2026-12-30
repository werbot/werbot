package tenancy

import (
	"testing"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// TestTenancyCore runs the case of every werbot.v1 method against a real
// server: A's owner with B's object ids gets NotFound, PermissionDenied or an
// answer without B's data, and B's data stays unchanged.
func TestTenancyCore(t *testing.T) {
	Run(t, werbottest.Start(t, werbottest.Options{}))
}
