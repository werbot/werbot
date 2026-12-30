package app

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/cli"
)

func TestRootHelpListsCommands(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, Run(context.Background(), []string{"--help"}, env(nil), &out))
	for _, cmd := range []string{"server", "gateway", "web", "migrate", "setup", "recordings", "version", "healthcheck"} {
		assert.Contains(t, out.String(), cmd)
	}
}

func TestRootNoArgsPrintsHelp(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, Run(context.Background(), nil, env(nil), &out))
	assert.Contains(t, out.String(), "Usage:")
}

func TestRunUnknownCommand(t *testing.T) {
	err := Run(context.Background(), []string{"bogus"}, env(nil), io.Discard)
	assert.ErrorContains(t, err, `unknown command "bogus" for "werbot-server"`)
}

func TestRoleFlagsUnchanged(t *testing.T) {
	ctx := context.Background()
	assert.NoError(t, Run(ctx, []string{"gateway", "--help"}, env(nil), io.Discard))
	err := Run(ctx, []string{"gateway", "--bogus"}, env(nil), io.Discard)
	assert.ErrorContains(t, err, "flag provided but not defined: -bogus")
	err = Run(ctx, []string{"server", "--with-gateway"}, env(nil), io.Discard)
	assert.ErrorContains(t, err, "WERBOT_DATABASE_URL")
}

func TestRootRejectsClientCommands(t *testing.T) {
	for _, name := range []string{"connect", "ssh", "ls"} {
		err := Run(context.Background(), []string{name}, env(nil), io.Discard)
		assert.ErrorContains(t, err, "unknown command", name)
	}
}

func TestRoleRejectsExtraArgs(t *testing.T) {
	for _, role := range []string{"version", "migrate", "healthcheck", "web"} {
		err := Run(context.Background(), []string{role, "x"}, env(nil), io.Discard)
		assert.ErrorContains(t, err, "unknown command", role)
	}
}

// TestRootUsesBinaryName: the root command takes the name werbot.Main got,
// so werbot-ee --help says werbot-ee; without a name it stays werbot-server.
func TestRootUsesBinaryName(t *testing.T) {
	help := func(ctx context.Context) string {
		var out bytes.Buffer
		require.NoError(t, Run(ctx, []string{"--help"}, env(nil), &out))
		return out.String()
	}
	assert.Contains(t, help(context.Background()), "werbot-server [command]", "positive control: the default name")
	for _, name := range []string{"werbot-server", "werbot-ee"} {
		out := help(cli.WithName(context.Background(), name))
		assert.Contains(t, out, name+" [command]")
		assert.Contains(t, out, name+" [command] --help")
	}
	assert.NotContains(t, help(cli.WithName(context.Background(), "werbot-ee")), "werbot-server")
}
