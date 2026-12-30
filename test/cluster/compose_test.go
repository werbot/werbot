//go:build cluster || load || redteam || sshd || compat

package cluster

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Unit tests of the harness, without docker: go test -tags cluster -short -run 'ComposeArgs|StandDirReadOnly' ./test/cluster/

// envValue is the value exec uses for key: the last entry of env wins.
func envValue(env []string, key string) string {
	v := ""
	for _, e := range env {
		if k, val, ok := strings.Cut(e, "="); ok && k == key {
			v = val
		}
	}
	return v
}

func TestComposeArgs(t *testing.T) {
	t.Setenv("SERVER_IMAGE", "werbot:from-make")
	t.Setenv("CLUSTER_BIN_DIR", "relative-from-make")
	files := []string{"/ee/test/stand/ee.yaml", "/ee/test/stand/fakes.yaml"}
	s := &Stand{project: "p", env: map[string]string{"GW_IDLE_TIMEOUT": "1m"}, files: files}
	core := []string{"-f", filepath.Join(standDir, "docker-compose.yaml"), "-f", filepath.Join(standDir, "..", "targets", "phase3.yaml")}

	cmd := s.command(t.Context(), map[string]string{"GW_IDLE_TIMEOUT": "2m"}, []string{"up", "-d"})
	want := append(append(append([]string{"docker", "compose", "-p", "p"}, core...), "-f", files[0], "-f", files[1]), "up", "-d")
	assert.Equal(t, want, cmd.Args, "core files, then Options.Files in order")
	assert.Equal(t, "werbot:from-make", envValue(cmd.Env, "SERVER_IMAGE"), "the environment of the process")
	assert.Equal(t, "2m", envValue(cmd.Env, "GW_IDLE_TIMEOUT"), "the call's env over the Up env")
	assert.Equal(t, binDir, envValue(cmd.Env, "CLUSTER_BIN_DIR"), "compose mounts the directory the harness writes")
	assert.True(t, filepath.IsAbs(binDir))

	s.env["SERVER_IMAGE"] = "werbot-ee:e2e"
	cmd = s.command(t.Context(), nil, []string{"down", "-v"})
	want = append(append(append([]string{"docker", "compose", "-p", "p"}, core...), "-f", files[0], "-f", files[1]), "--profile", "p3", "--profile", "copy", "down", "-v")
	assert.Equal(t, want, cmd.Args, "down covers the profiles p3 and copy")
	assert.Equal(t, "werbot-ee:e2e", envValue(cmd.Env, "SERVER_IMAGE"), "Options.Env over the environment of the process")

	// the compose files take the server image and every bin mount from the variables
	compose, err := os.ReadFile(filepath.Join(standDir, "docker-compose.yaml"))
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(string(compose), "image: ${SERVER_IMAGE:-werbot:cluster}"), "x-server and x-web")
	for _, name := range []string{"docker-compose.yaml", "../targets/phase3.yaml"} {
		b, err := os.ReadFile(filepath.Join(standDir, name)) //nolint:gosec // the compose files of the stand
		require.NoError(t, err)
		assert.NotRegexp(t, regexp.MustCompile(`\./\.bin/`), string(b), "%s mounts .bin directly", name)
		assert.Contains(t, string(b), "${CLUSTER_BIN_DIR:-./.bin}/", name)
	}
}

// TestStandDirReadOnly builds what Up builds and writes from a read-only copy
// of the core module (as EE stands use it from the module cache) into
// CLUSTER_BIN_DIR: nothing is written into the package directory.
func TestStandDirReadOnly(t *testing.T) {
	assert.Equal(t, filepath.Join(standDir, ".bin"), resolveBinDir(""), "default: .bin of the package")
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, dir, resolveBinDir(dir))
	root := filepath.Join(standDir, "..", "..")
	t.Chdir(dir)
	assert.Equal(t, filepath.Join(dir, "stand-bin"), resolveBinDir("stand-bin"), "relative to the working directory")

	tarball := filepath.Join(t.TempDir(), "core.tar")
	tool(t, root, "git", "archive", "-o", tarball, "HEAD")
	ro := filepath.Join(t.TempDir(), "core")
	require.NoError(t, os.Mkdir(ro, 0o750))
	tool(t, ro, "tar", "-xf", tarball)
	readOnly(t, ro)

	bin := filepath.Join(t.TempDir(), "stand-bin")
	useStand(t, filepath.Join(ro, "test", "cluster"), bin)
	env := []string{"CGO_ENABLED=0", "GOOS=linux", "GOARCH=" + runtime.GOARCH}
	require.NoError(t, buildTargets(t.Context(), env))
	require.NoError(t, buildWerbot(t.Context()))
	for _, name := range []string{"echotarget", "sshtarget", "httpecho", "cloudapi", "werbot", "certs/ca.pem", "certs/cloudapi.pem"} {
		assert.FileExists(t, filepath.Join(bin, name))
	}
	assert.NoDirExists(t, filepath.Join(ro, "test", "cluster", ".bin"))
}

func tool(t *testing.T, dir, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...) //nolint:gosec // fixed tools of the test
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s %v: %s", name, args, out)
}

// readOnly is chmod -R a-w on dir; the cleanup gives the owner write back so
// the temporary directory can be removed.
func readOnly(t *testing.T, dir string) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	chmod := func(mask func(fs.FileMode) fs.FileMode) error {
		return fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.Type()&fs.ModeSymlink != 0 {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			return root.Chmod(path, mask(info.Mode().Perm()))
		})
	}
	t.Cleanup(func() { _ = chmod(func(m fs.FileMode) fs.FileMode { return m | 0o200 }) })
	require.NoError(t, chmod(func(m fs.FileMode) fs.FileMode { return m &^ 0o222 }))
}

// useStand points the harness at the stand directory dir and the bin directory bin until the test ends.
func useStand(t *testing.T, dir, bin string) {
	t.Helper()
	oldStand, oldBin, oldCerts, oldWerbot := standDir, binDir, CertDir, werbotBin
	t.Cleanup(func() { standDir, binDir, CertDir, werbotBin = oldStand, oldBin, oldCerts, oldWerbot })
	standDir, binDir = dir, bin
	CertDir, werbotBin = filepath.Join(bin, "certs"), filepath.Join(bin, "werbot")
}
