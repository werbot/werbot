package clientauth

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

const (
	lockStale = 30 * time.Second
	lockWait  = 10 * time.Second
	lockStep  = 100 * time.Millisecond
)

// lockProfile takes <dir>/.lock and returns its release.
// ponytail: an O_EXCL lock file instead of flock — one code path on every OS;
// a crashed holder blocks others until the file is lockStale old.
func lockProfile(ctx context.Context, dir string) (func(), error) {
	path := filepath.Join(dir, ".lock")
	err := waitLock(ctx, path, runtime.GOOS, func() error {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // the lock file in the user's own profile directory
		if err != nil {
			return err
		}
		_ = f.Close()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return func() { _ = os.Remove(path) }, nil
}

// waitLock calls create, which makes the lock file path, until it succeeds or
// lockWait is over.
func waitLock(ctx context.Context, path, goos string, create func() error) error {
	deadline := time.Now().Add(lockWait)
	for {
		err := create()
		if err == nil {
			return nil
		}
		// Windows refuses access to a file that is just being removed, and gives
		// the same error in a directory without write permission.
		refused := goos == "windows" && errors.Is(err, fs.ErrPermission)
		if !refused && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if st, err := os.Stat(path); err == nil && time.Since(st.ModTime()) > lockStale && os.Remove(path) == nil {
			continue // it was abandoned by a crashed process
		}
		if time.Now().After(deadline) {
			if refused {
				return err
			}
			return fmt.Errorf("profile is locked by another werbot process: %s", path)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(lockStep):
		}
	}
}
