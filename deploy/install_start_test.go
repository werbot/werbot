package deploy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const serving, connected = "msg=\"gateway: serving\"\n", "msg=\"tunnel: connected\"\n"

func TestInstallConnected(t *testing.T) {
	for name, setup := range map[string]string{"deb": "", "rpm": "family=rpm key_file=$YUM_KEY source_file=$YUM_REPO"} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			m.setup = setup
			m.write("gateway.env", "WERBOT_GATEWAY_JOIN_TOKEN=old\nWERBOT_GATEWAY_SSH_ADDR=:2023\n")
			m.started(enrolled, serving+connected)
			code, out := m.run("install_package; start_gateway; undo=''; umask")
			require.Equal(t, 0, code, out)
			assert.Contains(t, m.read("env-at-start"), "WERBOT_GATEWAY_JOIN_TOKEN="+joinToken+"\n")
			assert.NotContains(t, m.read("env-at-start"), "=old")
			assert.Equal(t, "WERBOT_GATEWAY_SSH_ADDR=:2023\nWERBOT_GATEWAY_SERVER_URL=https://ui.example.test\nWERBOT_GATEWAY_DATA_DIR="+m.dir+"/data\n",
				m.read("gateway.env"))
			fi, err := os.Stat(filepath.Join(m.dir, "gateway.env"))
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
			assert.Contains(t, out, "0077", "umask of the script")
			assert.Equal(t, "0022\n", m.read("umask"), "umask of the package manager and its scripts")
			assert.Contains(t, m.read("key-mode"), "-rw-r--r--", "apt reads the key as another user")
			assert.NotContains(t, out, "was enrolled already")
			assert.Contains(t, m.read("calls"), "\nsystemctl reset-failed werbot-gateway\nsystemctl enable werbot-gateway\nsystemctl restart werbot-gateway\n",
				"repeated runs do not hit the start limit of systemd")
			assert.NotContains(t, m.read("calls"), "disable")
			assert.NotContains(t, m.read("calls")+out, joinToken)
		})
	}
}

// Success means a live tunnel. Every other end names its case, forgets the
// token, stops a gateway that cannot work without a new one and gives an
// enrolled one its earlier settings back.
func TestInstallNotConnected(t *testing.T) {
	const (
		unusable  = "saved identity is unusable (expired), re-enrollment needs a new join token\n"
		taken     = "bind: address already in use\n"
		stays     = "stays valid until it expires"
		newToken  = "create a new token and run the command again"
		noTunnel  = "enrolled but has no connection to the server: check that this machine reaches https://ui.example.test:8443"
		freePort  = "add --ssh-addr with a free one"
		goesAhead = "the gateway starts again with the settings it had before: check https://ui.example.test/resources/gateways"
	)
	for name, tc := range map[string]struct {
		before, after, journal string
		want, not              []string
		end                    string // of the gateway: stays, disabled, earlier
	}{
		"enrolled, no tunnel":                           {"", enrolled, serving, []string{noTunnel}, []string{newToken, stays}, "stays"},
		"enrolled before, no tunnel":                    {enrolled, "", serving, []string{noTunnel, stays}, []string{newToken}, "stays"},
		"not enrolled":                                  {"", "", "enroll: permission denied\n", []string{newToken}, []string{freePort, stays}, "disabled"},
		"unusable identity":                             {enrolled, "", unusable, []string{newToken}, []string{noTunnel, stays}, "disabled"},
		"unusable identity, enrolled on the second try": {enrolled, "", unusable + serving, []string{noTunnel}, []string{newToken, stays}, "stays"},
		"port taken":                                    {"", "", taken, []string{freePort, newToken}, []string{noTunnel, goesAhead}, "disabled"},
		"enrolled, port taken":                          {enrolled, "", taken, []string{freePort, stays, goesAhead}, []string{newToken, noTunnel}, "earlier"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			if tc.before != "" {
				m.write("gateway.json", tc.before)
			}
			m.write("gateway.env", earlierEnv)
			m.started(tc.after, tc.journal)
			code, out := m.run("ssh_addr=:22; install_package; start_gateway; echo done")
			assert.Equal(t, 1, code)
			for _, text := range tc.want {
				assert.Contains(t, out, text)
			}
			for _, text := range append(tc.not, "done") {
				assert.NotContains(t, out, text)
			}
			m.requireEnd(tc.end)
			assert.Equal(t, 30, strings.Count(m.read("calls"), "sleep"))
		})
	}
}

const earlierEnv = "WERBOT_GATEWAY_SERVER_URL=https://old.example.test\nWERBOT_GATEWAY_SSH_ADDR=:2023\n"

// requireEnd checks how a run that failed leaves the gateway.
func (m *machine) requireEnd(end string) {
	m.t.Helper()
	require.Contains(m.t, m.read("env-at-start"), joinToken)
	require.NotContains(m.t, m.read("gateway.env"), "JOIN_TOKEN")
	require.NoFileExists(m.t, filepath.Join(m.dir, "gateway.env.new"))
	calls := m.read("calls")
	require.Equal(m.t, end == "disabled", strings.Contains(calls, "systemctl disable --now werbot-gateway"))
	if end == "earlier" {
		require.Equal(m.t, earlierEnv, m.read("gateway.env"))
		require.Equal(m.t, earlierEnv, m.read("env-at-end"), "the gateway starts again with the earlier settings")
		return
	}
	if end == "disabled" {
		require.Equal(m.t, earlierEnv, m.read("gateway.env"), "a run without --ssh-addr does not meet the taken port again")
	} else {
		require.Contains(m.t, m.read("gateway.env"), "WERBOT_GATEWAY_SSH_ADDR=:22\n")
	}
	require.Equal(m.t, 1, strings.Count(calls, "systemctl restart"))
}

// A journal without the lines of the gateway proves nothing, neither way.
func TestInstallJournalSilent(t *testing.T) {
	m := newMachine(t)
	m.write("on-restart", `touch "$M/active"; cp "$M/state-text" "$M/gateway.json"`)
	m.write("state-text", enrolled)
	code, out := m.run("ssh_addr=:22; install_package; start_gateway; echo done")
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "the service runs, but its journal does not show the connection")
	assert.Contains(t, out, "check https://ui.example.test/resources/gateways")
	for _, text := range []string{"new token", "did not start", "done"} {
		assert.NotContains(t, out, text)
	}
	m.requireEnd("stays")
}

// The line of an earlier process is no proof, and neither is one of a process
// that ended.
func TestInstallIgnoresEarlierConnection(t *testing.T) {
	m := newMachine(t)
	m.started(enrolled, serving)
	m.write("on-sleep", `echo "tunnel: connected" >"$M/journal-all"`)
	code, _ := m.run("install_package; start_gateway")
	assert.Equal(t, 1, code)

	m = newMachine(t)
	m.started(enrolled, serving+connected)
	m.write("on-sleep", `rm -f "$M/active"`)
	code, _ = m.run("install_package; start_gateway")
	assert.Equal(t, 1, code)
}

func TestInstallTokenNotUsed(t *testing.T) {
	m := newMachine(t)
	m.write("gateway.json", enrolled)
	m.started("", serving+connected)
	code, out := m.run("install_package; start_gateway; undo=''")
	assert.Equal(t, 0, code)
	assert.Contains(t, out, "it did not use the join token, which stays valid until it expires")
}

func TestInstallInterrupted(t *testing.T) {
	for _, sig := range []string{"HUP", "INT", "TERM"} {
		for state, end := range map[string]string{"": "disabled", enrolled: "earlier"} {
			m := newMachine(t)
			m.write("gateway.env", earlierEnv)
			m.write("gateway.json", state)
			m.started("", "")
			m.write("on-sleep", "kill -"+sig+" $PPID")
			code, out := m.run("ssh_addr=:22; install_package; start_gateway; echo done")
			assert.Equal(t, 1, code, sig)
			assert.Contains(t, out, "interrupted", sig)
			assert.NotContains(t, out, "done", sig)
			m.requireEnd(end)
		}
	}
}

// A signal before the restart: the gateway of the earlier run still serves, but
// gateway.env has the new settings already.
func TestInstallInterruptedBeforeRestart(t *testing.T) {
	m := newMachine(t)
	m.write("gateway.env", earlierEnv)
	m.write("gateway.json", enrolled)
	m.write("invocation", "now\n")
	m.write("active", "")
	m.write("journal-now", serving+connected)
	code, _ := m.run("install_package; systemctl() { [ $1 != enable ] || kill -TERM $$; command systemctl \"$@\"; }; ssh_addr=:22; start_gateway")
	assert.Equal(t, 1, code)
	assert.Equal(t, earlierEnv, m.read("gateway.env"))
}

// A second signal does not stop the way back.
func TestInstallInterruptedTwice(t *testing.T) {
	m := newMachine(t)
	m.write("gateway.env", earlierEnv)
	m.write("gateway.json", enrolled)
	m.started("", "")
	code, out := m.run(`install_package; journalctl() { kill -TERM $$; command journalctl "$@"; }; ssh_addr=:22; start_gateway; echo done`)
	assert.Equal(t, 1, code)
	assert.Equal(t, 1, strings.Count(out, "interrupted"))
	assert.NotContains(t, out, "done")
	m.requireEnd("earlier")
}

// The way back to the earlier package is named only when the package changed.
func TestInstallPackageChanged(t *testing.T) {
	const text = "the package has changed: --version 1.4.2 goes back"
	for name, tc := range map[string]struct {
		have, now string
		want      bool
	}{"changed": {"1.4.2", "1.5.0", true}, "same": {"1.4.2", "1.4.2", false}, "none before": {"", "1.5.0", false}} {
		m := newMachine(t)
		m.write("gateway.env", earlierEnv)
		m.write("gateway.json", enrolled)
		if tc.have != "" {
			m.write("installed", "installed "+tc.have+"\n")
		}
		m.started("", "panic\n")
		code, out := m.run(`pick_version; install_package; echo installed ` + tc.now + ` >"$M/installed"; ssh_addr=:22; start_gateway`)
		assert.Equal(t, 1, code, name)
		assert.Equal(t, tc.want, strings.Contains(out, text), name)
		assert.Equal(t, tc.want, strings.Contains(out, "goes back"), name)
		m.requireEnd("earlier")
	}
}
