package deploy

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	gatewayID = "0195aaaa-0000-7000-8000-000000000001"
	enrolled  = `{"gateway_id":"` + gatewayID + `","instance_id":"i1","tunnel_url":"https://ui.example.test:8443"}`
	joinToken = "wjt_example-token" //nolint:gosec // no server issued it
)

// machine is a directory that stands for the machine: the functions of
// install.sh work on files below it, and PATH holds stubs and a few harmless
// tools only. The steps of the installation run there one by one; the whole
// script runs in the containers of test/install.
type machine struct {
	t     *testing.T
	dir   string
	setup string // shell lines before the steps
}

// Every stub writes its arguments to the file calls. The package managers write
// what they find as well: their umask and the mode of the key.
var stubs = map[string]string{
	"apt-get":    `umask >"$M/umask"; ls -l "$M/werbot.asc" >"$M/key-mode"; [ ! -e "$M/apt-fails" ] || { cat "$M/apt-fails" >&2; exit 100; }`,
	"dnf":        `umask >"$M/umask"; ls -l "$M/RPM-GPG-KEY-werbot" >"$M/key-mode"; [ ! -e "$M/dnf-fails" ]`,
	"sleep":      `[ ! -e "$M/on-sleep" ] || . "$M/on-sleep"`,
	"sshd":       `[ ! -e "$M/sshd-fails" ] || { cat "$M/sshd-fails" >&2; exit 255; }`,
	"systemctl":  systemctlStub,
	"journalctl": `case $1 in _SYSTEMD_INVOCATION_ID=now) cat "$M/journal-now" ;; *) cat "$M/journal-all" ;; esac 2>/dev/null`,
	"dpkg-query": `cat "$M/installed" 2>/dev/null`,
	"rpm":        `cat "$M/installed" 2>/dev/null`,
}

// env-at-start is gateway.env at the first restart, env-at-end at the last one.
const systemctlStub = `case "$*" in
restart*)
	[ -e "$M/env-at-start" ] || cp "$M/gateway.env" "$M/env-at-start"
	cp "$M/gateway.env" "$M/env-at-end"
	echo now >"$M/invocation"
	[ ! -e "$M/on-restart" ] || . "$M/on-restart" ;;
*InvocationID*) cat "$M/invocation" 2>/dev/null ;;
daemon-reload) [ ! -e "$M/unit-new" ] || mv "$M/unit-new" "$M/unit-file" ;;
*FragmentPath*) cat "$M/unit-file" 2>/dev/null ;;
*NRestarts*) [ -e "$M/restarts" ] && cat "$M/restarts" || echo 0 ;;
*ssh.socket) false ;;
is-active*) [ -e "$M/active" ] ;;
esac`

func newMachine(t *testing.T) *machine {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("install.sh is for Linux and never runs on a developer machine")
	}
	m := &machine{t: t, dir: t.TempDir()}
	bin := filepath.Join(m.dir, "bin")
	require.NoError(t, os.Mkdir(bin, 0o700))
	for name, body := range stubs {
		script := "#!/bin/sh\nPATH=/usr/bin:/bin\necho \"" + name + " $*\" >>\"$M/calls\"\n" + body + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700)) //nolint:gosec // a stub has to be executable
	}
	for _, tool := range []string{"base64", "cat", "cut", "date", "grep", "mkdir", "mv", "rm", "sed", "sha256sum", "sort", "tail"} {
		path, err := exec.LookPath(tool)
		require.NoError(t, err)
		require.NoError(t, os.Symlink(path, filepath.Join(bin, tool)))
	}
	return m
}

func (m *machine) write(name, content string) {
	m.t.Helper()
	require.NoError(m.t, os.WriteFile(filepath.Join(m.dir, name), []byte(content), 0o600))
}

// read returns a file of the machine, "" when it is missing.
func (m *machine) read(name string) string {
	m.t.Helper()
	b, err := os.ReadFile(filepath.Join(m.dir, name)) //nolint:gosec // a file of the test directory
	if err != nil {
		require.ErrorIs(m.t, err, os.ErrNotExist)
	}
	return string(b)
}

// run runs steps, functions of install.sh, and returns the exit code and the output.
func (m *machine) run(steps string) (int, string) {
	m.t.Helper()
	functions, ok := strings.CutSuffix(InstallScript, "\nmain \"$@\" </dev/null\n")
	require.True(m.t, ok, "the script starts from its last line only")
	paths := map[string]string{"ENV_FILE": "gateway.env", "DATA_DIR": "data", "STATE_FILE": "gateway.json", "APT_KEY": "werbot.asc",
		"APT_LIST": "werbot.list", "YUM_KEY": "RPM-GPG-KEY-werbot", "YUM_REPO": "werbot.repo"}
	var b strings.Builder
	b.WriteString(functions)
	for _, name := range slices.Sorted(maps.Keys(paths)) {
		b.WriteString("\n" + name + "=$M/" + paths[name])
	}
	b.WriteString("\nWERBOT_URL=https://ui.example.test WERBOT_VERSION=1.5.0 token=" + joinToken +
		" key=NEWKEY repo=https://pkg.example.test version='' named='' have='' ssh_addr='' undo=''" +
		"\nfamily=deb key_file=$APT_KEY source_file=$APT_LIST\n" + m.setup + "\n" + steps + "\n")
	cmd := exec.CommandContext(m.t.Context(), "/bin/sh", "-s")
	cmd.Stdin = strings.NewReader(b.String())
	cmd.Env = []string{"M=" + m.dir, "PATH=" + filepath.Join(m.dir, "bin")}
	out, _ := cmd.CombinedOutput()
	return cmd.ProcessState.ExitCode(), string(out)
}

// started sets what the restarted gateway does; one without a line about its
// work ends soon and starts again.
func (m *machine) started(state, journal string) {
	m.write("journal-text", journal)
	m.write("state-text", state)
	m.write("on-restart", `cat "$M/journal-text" >"$M/journal-now"; cp "$M/journal-now" "$M/journal-all"
touch "$M/active"; grep -q serving "$M/journal-now" || echo 9 >"$M/restarts"
[ ! -s "$M/state-text" ] || cp "$M/state-text" "$M/gateway.json"`)
}
