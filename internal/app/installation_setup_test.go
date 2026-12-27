package app

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestAddressBeforeSetup: until the setup a server under another address records it, says
// what has changed in one line and works, also beside a replica under the former one. From
// the setup on another address holds the server, also when no account is left.
func TestAddressBeforeSetup(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	const again = "installation is not set up yet: "
	first := startMarked(t, dbURL, testPublicURL, nil)
	first.requireActs(t)
	assert.Len(t, said(t, first.log.String(), "installation recorded"), 1)

	second := startMarked(t, dbURL, otherPublicURL, nil)
	second.requireActs(t)
	first.requireActs(t)
	lines := said(t, second.log.String(), again)
	require.Len(t, lines, 1)
	assert.Equal(t, "INFO", lines[0]["level"])
	assert.Equal(t, "address", lines[0]["changed"])
	assert.Equal(t, "copy.example.test", lines[0]["address"])
	assert.Equal(t, "localhost:8080", lines[0]["recorded_address"])
	assert.Empty(t, said(t, second.log.String(), "installation recorded"))
	first.stop()
	second.stop()

	second = startMarked(t, dbURL, otherPublicURL, nil)
	second.requireActs(t)
	assert.Empty(t, said(t, second.log.String(), again), "once")
	second.stop()

	e := cli.Env{Getenv: env(markedEnv(t, dbURL, otherPublicURL)), Stdin: strings.NewReader(operatorPassword), Stdout: io.Discard, Stderr: io.Discard}
	require.NoError(t, cli.Execute(t.Context(), NewRootCommand(e, Options{}),
		[]string{"setup", "--email", "olga@example.com", "--login", "olga", "--name", "Olga", "--organization", "Acme"}))
	held := func() {
		t.Helper()
		s := startMarked(t, dbURL, testPublicURL, nil)
		s.requireStopped(t)
		assert.Len(t, said(t, s.log.String(), notConfirmed), 1)
		s.stop()
	}
	held()
	for _, table := range []string{"organization", "users"} {
		_, err := sys.Exec(t.Context(), "DELETE FROM "+table)
		require.NoError(t, err)
	}
	require.Zero(t, countRows(t, sys, "SELECT count(*) FROM users"))
	held()
}

// TestConfirmBeforeSetup: the command does not call another address recorded that is not,
// and changes nothing.
func TestConfirmBeforeSetup(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	s := confirmStand{pool: pool, sys: dbtest.SystemPool(t, pool), dbURL: dbURL, admin: "nobody@example.test"}
	startMarked(t, dbURL, testPublicURL, nil).stop()
	before, _ := recordedMarks(t, s.sys)
	const text = "Nothing to confirm: nobody has set up the installation yet. The next server that starts without WERBOT_OUTBOUND=off records the new values by itself:\n" +
		"  address: copy.example.test, before localhost:8080\n"
	for off, want := range map[string]string{"": text, "off": text + "WERBOT_OUTBOUND is off: the server stays held until it starts without it.\n"} {
		out, err := s.confirm(t, otherPublicURL, map[string]string{"WERBOT_OUTBOUND": off})
		require.NoError(t, err)
		assert.Equal(t, want, out)
	}
	after, _ := recordedMarks(t, s.sys)
	assert.Equal(t, before, after)
}
