package clientauth

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A refused lock file is a busy lock on Windows only, and an error that stays is
// reported as it came: it can also mean a directory without write permission.
func TestWaitLock(t *testing.T) {
	refusal := &fs.PathError{Op: "open", Path: ".lock", Err: fs.ErrPermission}
	exists := &fs.PathError{Op: "open", Path: ".lock", Err: fs.ErrExist}
	const always = 1 << 30
	for _, c := range []struct {
		name  string
		goos  string
		err   error
		fails int // attempts that end with err
		want  string
		waits bool // until lockWait is over
	}{
		{"being removed", "windows", refusal, 3, "", false},
		{"held", "windows", exists, 3, "", false},
		{"no permission", "windows", refusal, always, refusal.Error(), true},
		{"held too long", "windows", exists, always, "profile is locked by another werbot process: ", true},
		{"no permission on Linux", "linux", refusal, always, refusal.Error(), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".lock")
			synctest.Test(t, func(t *testing.T) {
				start, tries := time.Now(), 0
				err := waitLock(t.Context(), path, c.goos, func() error {
					if tries++; tries > c.fails {
						return nil
					}
					return c.err
				})
				if c.want == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, c.want)
				}
				assert.Equal(t, c.waits, time.Since(start) >= lockWait, "waited %s", time.Since(start))
			})
		})
	}
}

// An abandoned lock file that cannot be removed ends the wait like a held one.
func TestWaitLockStaleStays(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lock")
	require.NoError(t, os.MkdirAll(filepath.Join(path, "x"), 0o700)) // Remove fails: not empty
	require.NoError(t, os.Chtimes(path, time.Unix(0, 0), time.Unix(0, 0)))
	synctest.Test(t, func(t *testing.T) {
		err := waitLock(t.Context(), path, "linux", func() error { return fs.ErrExist })
		require.ErrorContains(t, err, "profile is locked by another werbot process")
	})
}
