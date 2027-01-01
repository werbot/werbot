//go:build !windows

package server_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/version"
	"github.com/werbot/werbot/pkg/werbot/server"
)

// A binary built like werbot-server-ee (werbot.Main(name, server.Run)) answers the
// werbot-server roles.
func TestServerRunVersion(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, server.Run(context.Background(), []string{"version"}, func(string) string { return "" }, &out))
	assert.Equal(t, version.String()+"\n", out.String())
}
