//go:build install

package install

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSplitKeepsStreamsApart: a command that writes to both streams gives a clean stdout. Without the split
// a notice such as "gpg: directory '/root/.gnupg' created" lands inside the line a test parses. No stand needed.
func TestSplitKeepsStreamsApart(t *testing.T) {
	stdout, stderr, err := split(exec.Command("sh", "-c", "printf 'pub:'; printf 'notice\\n' >&2; echo ':4096:1:'"))
	require.NoError(t, err)
	assert.Equal(t, "pub::4096:1:\n", stdout)
	assert.Equal(t, "notice\n", stderr)
}

// requireCleanStdout runs a command on the machine that writes to both streams: the helpers that return a
// value (sh, out, run) must give stdout alone, runAll both.
func (m *machine) requireCleanStdout() {
	m.t.Helper()
	const both = "printf 'out '; printf 'err\\n' >&2; echo more"
	assert.Equal(m.t, "out more\n", m.sh(both))
	assert.Equal(m.t, "out more", m.out(both))
	stdout, code := m.run(both)
	assert.Zero(m.t, code)
	assert.Equal(m.t, "out more\n", stdout)
	all, _ := m.runAll(both)
	assert.Contains(m.t, all, "err")
	assert.Contains(m.t, all, "more")
}
