//go:build unix

package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The docker in PATH writes its arguments to calls; a pull fails as long as
// the file failures has lines, and takes one of them. It has the image "local".
const (
	fakeDocker = `#!/bin/sh
echo "docker $*" >> "$DIR/calls"
[ "$*" != version ] || [ ! -e "$DIR/nodaemon" ] || { echo "Cannot connect to the Docker daemon" >&2; exit 1; }
case "$*" in version | "image inspect local") exit 0 ;; "image inspect"*) exit 1 ;; esac
[ -s "$DIR/failures" ] || exit 0
sed -i.bak 1d "$DIR/failures"
echo "error from registry: retry-after: 1ms, allowed: 44000/minute" >&2
exit 18
`
	fakeSleep = "#!/bin/sh\necho \"sleep $*\" >> \"$DIR/calls\"\n"
)

// pull runs pull.sh against a docker that fails so many pulls first; it
// returns the calls of docker and sleep after the first (docker version), the
// output and the exit code.
func pull(t *testing.T, noDaemon bool, failures int, args ...string) (calls []string, out string, code int) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{"docker": fakeDocker, "sleep": fakeSleep, "failures": strings.Repeat("x\n", failures),
		"Dockerfile": "ARG BUILDER=go:1\nARG BASE\nFROM ${BUILDER} AS go\nFROM base/a:1 AS a\nFROM a\n", "stand.yaml": `    build: { args: { BASE: "base/b:2@sha256:00" } }`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil { //nolint:gosec // G306: the fakes are programs
			t.Fatal(err)
		}
	}
	if noDaemon {
		if err := os.WriteFile(filepath.Join(dir, "nodaemon"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script, err := filepath.Abs("pull.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", append([]string{script}, args...)...) //nolint:gosec // G204: the script of this directory
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "DIR="+dir, "PATH="+dir+":"+os.Getenv("PATH"))
	b, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(filepath.Join(dir, "calls")) //nolint:gosec // G304: a file of the test
	if err != nil {
		t.Fatal(err)
	}
	calls = strings.Split(strings.TrimSpace(string(log)), "\n")
	if calls[0] != "docker version" {
		t.Errorf("the first call is %q, want docker version", calls[0])
	}
	return calls[1:], string(b), cmd.ProcessState.ExitCode()
}

const composePull = "docker compose -f x.yaml pull web --quiet --ignore-buildable --policy missing"

func TestPull(t *testing.T) {
	compose := []string{"docker", "compose", "-f", "x.yaml", "pull", "web"}
	for name, c := range map[string]struct {
		failures int
		args     []string
		calls    []string
		code     int
	}{
		"compose, at once":         {0, compose, []string{composePull}, 0},
		"compose, two failures":    {2, compose, []string{composePull, "sleep 10", composePull, "sleep 30", composePull}, 0},
		"compose, always fails":    {9, compose, []string{composePull, "sleep 10", composePull, "sleep 30", composePull, "sleep 60", composePull}, 18},
		"compose with variables":   {0, append([]string{"env", "A=1"}, compose...), []string{composePull}, 0},
		"an image that is there":   {9, []string{"local"}, []string{"docker image inspect local"}, 0},
		"base images of files":     {1, []string{"Dockerfile", "stand.yaml"}, []string{"docker image inspect go:1", "docker pull --quiet go:1", "sleep 10", "docker pull --quiet go:1", "docker image inspect base/a:1", "docker pull --quiet base/a:1", "docker image inspect base/b:2@sha256:00", "docker pull --quiet base/b:2@sha256:00"}, 0},
		"no second image after it": {9, []string{"a:1", "b:1"}, []string{"docker image inspect a:1", "docker pull --quiet a:1", "sleep 10", "docker pull --quiet a:1", "sleep 30", "docker pull --quiet a:1", "sleep 60", "docker pull --quiet a:1"}, 18},
	} {
		t.Run(name, func(t *testing.T) {
			calls, out, code := pull(t, false, c.failures, c.args...)
			if got, want := strings.Join(calls, "\n"), strings.Join(c.calls, "\n"); got != want || code != c.code {
				t.Errorf("exit code %d, want %d; calls:\n%s\nwant:\n%s", code, c.code, got, want)
			}
			if n := strings.Count(out, "trying again in"); n != strings.Count(strings.Join(c.calls, "\n"), "sleep") {
				t.Errorf("%d tries announced in\n%s", n, out)
			}
			if c.code != 0 && (!strings.Contains(out, "retry-after: 1ms") || !strings.Contains(out, "gave up after 4 tries, exit code 18")) {
				t.Errorf("the error of docker or the last line is missing in\n%s", out)
			}
		})
	}
}

// Without a daemon every pull would fail: the script ends at the first call.
func TestPullWithoutDaemon(t *testing.T) {
	for _, args := range [][]string{{"docker", "compose", "pull"}, {"a:1"}} {
		calls, out, code := pull(t, true, 0, args...)
		if len(calls) != 0 || code != 1 || !strings.Contains(out, "Cannot connect to the Docker daemon") {
			t.Errorf("%v: exit code %d, more calls %q, output:\n%s", args, code, calls, out)
		}
	}
}
