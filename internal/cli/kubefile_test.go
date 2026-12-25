package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// assertMode checks the mode where there is one: Windows has no POSIX modes.
func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	st, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, want, st.Mode().Perm(), path)
	}
}

func TestKubeconfigSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("making a symbolic link needs a privilege on Windows")
	}
	h := newKubeHarness(t)
	target := filepath.Join(t.TempDir(), "real")
	require.NoError(t, os.WriteFile(target, []byte("apiVersion: v1\n"), 0o600))
	require.NoError(t, os.Symlink(target, h.config))
	require.NoError(t, h.login())
	st, err := os.Lstat(h.config)
	require.NoError(t, err)
	assert.NotZero(t, st.Mode()&os.ModeSymlink, "still a link")
	assert.Contains(t, readFile(t, target), "werbot-prod")

	require.NoError(t, os.Remove(target))
	assert.ErrorContains(t, h.login(), "link to a missing file")
	assert.NoFileExists(t, target)
}

func TestKubeconfigIsADirectory(t *testing.T) {
	h := newKubeHarness(t)
	require.NoError(t, os.Mkdir(h.config, 0o700))
	assert.ErrorContains(t, h.login(), "not a regular file")
	assert.NoFileExists(t, h.config+".lock")
}

func TestKubeconfigMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no POSIX modes")
	}
	for had, want := range map[os.FileMode]os.FileMode{0o644: 0o600, 0o666: 0o600, 0o600: 0o600, 0o400: 0o400} {
		h := newKubeHarness(t)
		h.write(t, "")
		require.NoError(t, os.Chmod(h.config, had))
		require.NoError(t, h.login())
		assertMode(t, h.config, want)
	}
}

func TestKubeconfigLock(t *testing.T) {
	h := newKubeHarness(t)
	h.write(t, "apiVersion: v1\n")
	require.NoError(t, os.WriteFile(h.config+".lock", nil, 0o600))
	assert.ErrorContains(t, h.login(), h.config+".lock")
	assert.Equal(t, "apiVersion: v1\n", readFile(t, h.config))
	assert.FileExists(t, h.config+".lock", "the lock of another program stays")

	require.NoError(t, os.Remove(h.config+".lock"))
	require.NoError(t, h.login())
	assert.NoFileExists(t, h.config+".lock")
}

func TestKubeconfigLockedDuringEdit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "made")
	path := filepath.Join(dir, "config")
	require.NoError(t, updateKubeconfig(path, func([]byte) ([]byte, error) {
		assert.FileExists(t, path+".lock")
		return []byte("x"), nil
	}))
	assert.NoFileExists(t, path+".lock")
	assertMode(t, dir, 0o700)
}

// The home directory of the process is never a fallback: without the
// variables of the command there is no path, and nothing is written.
func TestKubeconfigHomeGuard(t *testing.T) {
	h := newKubeHarness(t)
	for _, k := range []string{"HOME", "USERPROFILE", "KUBECONFIG"} {
		delete(h.vars, k)
	}
	assert.ErrorContains(t, h.login(), "home directory is unknown")
	assert.Empty(t, h.apps.ids)
	entries, err := os.ReadDir(h.userHome)
	require.NoError(t, err)
	assert.Empty(t, entries, "the process home stays untouched")

	home := t.TempDir()
	h.vars["HOME"], h.vars["USERPROFILE"] = home, home
	require.NoError(t, h.login())
	assert.FileExists(t, filepath.Join(home, ".kube", "config"))

	flag := filepath.Join(t.TempDir(), "sub", "kc")
	h.vars["KUBECONFIG"] = h.config
	require.NoError(t, h.run("kube", "login", "prod", "--kubeconfig", flag))
	assert.FileExists(t, flag)
	assert.NoFileExists(t, h.config, "the flag wins")

	second := filepath.Join(t.TempDir(), "second")
	require.NoError(t, os.WriteFile(second, []byte("untouched"), 0o600))
	h.vars["KUBECONFIG"] = strings.Join([]string{"", h.config, second}, string(os.PathListSeparator))
	require.NoError(t, h.login())
	assert.FileExists(t, h.config, "the first path of KUBECONFIG")
	assert.Equal(t, "untouched", readFile(t, second))
}

func TestKubeconfigPathChoice(t *testing.T) {
	unix, win, drive := t.TempDir(), t.TempDir(), t.TempDir()
	withConfig := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(withConfig, ".kube"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(withConfig, ".kube", "config"), nil, 0o600))
	for _, c := range []struct {
		goos string
		env  map[string]string
		home string
	}{
		{"linux", map[string]string{"HOME": unix, "USERPROFILE": win}, unix},
		{"windows", map[string]string{"USERPROFILE": win}, win},
		{"windows", map[string]string{"HOME": unix, "USERPROFILE": win}, unix},
		{"windows", map[string]string{"HOME": unix, "USERPROFILE": withConfig}, withConfig},
		{"windows", map[string]string{"HOMEDRIVE": drive, "HOMEPATH": string(os.PathSeparator) + "u"}, filepath.Join(drive, "u")},
	} {
		got, err := kubeconfigPath("", func(k string) string { return c.env[k] }, c.goos)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(c.home, ".kube", "config"), got, "%s %v", c.goos, c.env)
	}
	_, err := kubeconfigPath("", func(string) string { return "" }, "windows")
	assert.Error(t, err)
}
