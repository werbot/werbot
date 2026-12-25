//go:build !windows

package connectcli

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shortDir is a new 0700 directory with a short path: unix socket paths are
// limited to ~104 bytes.
func shortDir(t *testing.T) string {
	t.Helper()
	base, err := os.MkdirTemp("", "wl")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	return base
}

// A socket in a directory Listen creates is 0600 in a 0700 directory.
func TestListenUnix0600(t *testing.T) {
	dir := filepath.Join(shortDir(t), "run")
	path := filepath.Join(dir, "s.sock")
	e := startEcho(t, ListenSpec{Network: "unix", Addr: path})
	echoPing(t, e.dial(t), "ping")
	fi, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	fi, err = os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), fi.Mode().Perm())
}

// An existing directory is used only when it is this user's and 0700; any
// other (wider mode, symlink, another owner) is refused before a socket file exists.
func TestListenUnixDir(t *testing.T) {
	good := shortDir(t) // MkdirTemp: this user's, 0700
	e := startEcho(t, ListenSpec{Network: "unix", Addr: filepath.Join(good, "s.sock")})
	echoPing(t, e.dial(t), "ping")

	wide := filepath.Join(good, "wide")
	require.NoError(t, os.Mkdir(wide, 0o700))
	require.NoError(t, os.Chmod(wide, 0o750)) //nolint:gosec // the mode under test
	link := filepath.Join(good, "link")
	require.NoError(t, os.Symlink(good, link))
	for _, dir := range []string{wide, link} {
		path := filepath.Join(dir, "x.sock")
		_, err := Listen(t.Context(), ListenSpec{Network: "unix", Addr: path})
		assert.EqualError(t, err, "socket directory "+dir+" must be this user's with mode 0700", dir)
		assert.NoFileExists(t, path)
	}

	prev := ownedByMe // a 0700 directory of another user
	ownedByMe = func(os.FileInfo) bool { return false }
	t.Cleanup(func() { ownedByMe = prev })
	path := filepath.Join(good, "y.sock")
	_, err := Listen(t.Context(), ListenSpec{Network: "unix", Addr: path})
	assert.EqualError(t, err, "socket directory "+good+" must be this user's with mode 0700")
	assert.NoFileExists(t, path)
}

// ownedByMe compares the owner of a file with this process's uid.
func TestOwnedByMe(t *testing.T) {
	me := uint32(os.Getuid()) //nolint:gosec // a uid
	assert.True(t, ownedByMe(statInfo{&syscall.Stat_t{Uid: me}}))
	assert.False(t, ownedByMe(statInfo{&syscall.Stat_t{Uid: me + 1}}))
	assert.False(t, ownedByMe(statInfo{nil}), "no owner known")
}

// statInfo is a FileInfo with only its Sys value.
type statInfo struct{ sys any }

func (s statInfo) Name() string       { return "" }
func (s statInfo) Size() int64        { return 0 }
func (s statInfo) Mode() os.FileMode  { return os.ModeDir | 0o700 }
func (s statInfo) ModTime() time.Time { return time.Time{} }
func (s statInfo) IsDir() bool        { return true }
func (s statInfo) Sys() any           { return s.sys }
