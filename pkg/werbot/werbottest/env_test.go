package werbottest

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStartEnv: a variable of Options.Env reaches its server alone: not a
// second one that runs beside it, and not the environment of the process.
func TestStartEnv(t *testing.T) {
	const name = "WERBOT_LOG_LEVEL"
	before, set := os.LookupEnv(name)
	var quiet, normal syncWriter
	Start(t, Options{Log: &quiet, Env: map[string]string{name: "error"}})
	Start(t, Options{Log: &normal})
	assert.NotContains(t, quiet.String(), "server started")
	assert.Contains(t, normal.String(), "server started")
	after, setNow := os.LookupEnv(name)
	assert.Equal(t, before, after)
	assert.Equal(t, set, setNow)
}

// TestStartEnvRefusesOwnVariables: a variable Start sets itself ends the test
// before a server runs.
func TestStartEnvRefusesOwnVariables(t *testing.T) {
	own := serverEnv(t, "postgres://test")
	require.Contains(t, own, "WERBOT_DATABASE_URL")
	for name, value := range own {
		require.EqualError(t, addEnv(own, map[string]string{name: "x"}), "werbottest: Options.Env must not set "+name+": Start sets it")
		assert.Equal(t, value, own[name], "not overridden")
	}

	log := &syncWriter{}
	assert.Equal(t, "werbottest: Options.Env must not set WERBOT_DATABASE_URL: Start sets it", fatalOf(t, func(tb testing.TB) {
		Start(tb, Options{Log: log, Env: map[string]string{"WERBOT_DATABASE_URL": "postgres://other"}})
	}))
	assert.Empty(t, log.String(), "no server ran")
}
