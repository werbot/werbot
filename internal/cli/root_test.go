package cli

import (
	"bytes"
	"context"
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/version"
)

func runRoot(args []string, getenv func(string) string) (string, error) {
	var out bytes.Buffer
	err := Run(context.Background(), args, getenv, &out)
	return out.String(), err
}

func noEnv(string) string { return "" }

func TestRootHelpListsClientCommands(t *testing.T) {
	out, err := runRoot([]string{"--help"}, noEnv)
	require.NoError(t, err)
	for _, name := range []string{"login", "ls", "ssh", "connect", "mcp", "agent", "agents", "host", "version"} {
		assert.Regexp(t, `(?m)^\s+`+name+`\s`, out, name)
	}
	for _, name := range []string{"server", "gateway", "migrate", "healthcheck"} {
		assert.NotRegexp(t, regexp.MustCompile(`(?m)^\s+`+name+`\s`), out, name)
	}
}

func TestRootNoArgsPrintsHelp(t *testing.T) {
	out, err := runRoot(nil, noEnv)
	require.NoError(t, err)
	assert.Contains(t, out, "Usage:")
}

func TestRunServerIsUnknown(t *testing.T) {
	_, err := runRoot([]string{"server"}, noEnv)
	assert.EqualError(t, err, `unknown command "server" for "werbot"`)
}

func TestRunVersion(t *testing.T) {
	out, err := runRoot([]string{"version"}, noEnv)
	require.NoError(t, err)
	assert.Equal(t, version.String()+"\n", out)
}

// A single argument with the ssh askpass variables set is a prompt, not a command.
func TestRunAskpass(t *testing.T) {
	if tty, err := os.Open("/dev/tty"); err == nil {
		_ = tty.Close()
		t.Skip("a controlling terminal would wait for input")
	}
	self, err := os.Executable()
	require.NoError(t, err)
	getenv := func(k string) string {
		return map[string]string{"SSH_ASKPASS_REQUIRE": "force", "SSH_ASKPASS": self}[k]
	}
	out, err := runRoot([]string{"Password: "}, getenv)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "unknown command")
	assert.Empty(t, out)
}
