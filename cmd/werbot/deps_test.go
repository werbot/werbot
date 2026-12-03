package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The client binary stays small: it must not link the server, gateway,
// database or web UI packages.
func TestClientDepsExcludeServer(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go is not in PATH")
	}
	out, err := exec.Command(gobin, "list", "-deps", "github.com/werbot/werbot/cmd/werbot").CombinedOutput() //nolint:gosec // fixed binary and arguments
	require.NoError(t, err, string(out))
	deps := strings.Fields(string(out))
	for _, pkg := range []string{
		"internal/app", "internal/gateway", "internal/platform/db", "internal/webui", "web",
	} {
		require.False(t, slices.Contains(deps, "github.com/werbot/werbot/"+pkg), "client links %s", pkg)
	}
}
