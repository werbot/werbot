package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/werbot/werbot/internal/clientauth"
)

// kubeconfigPath is the file werbot kube login writes: file, else the first of
// KUBECONFIG, else .kube/config in the home directory kubectl takes. The home
// comes from getenv alone, never from the process behind it.
func kubeconfigPath(file string, getenv func(string) string, goos string) (string, error) {
	if file != "" {
		return file, nil
	}
	list := filepath.SplitList(getenv("KUBECONFIG"))
	if i := slices.IndexFunc(list, func(p string) bool { return p != "" }); i >= 0 {
		return list[i], nil
	}
	home := kubeHome(getenv, goos)
	if home == "" {
		return "", errors.New("the home directory is unknown; set KUBECONFIG or --kubeconfig")
	}
	return filepath.Join(home, ".kube", "config"), nil
}

// kubeHome follows client-go (util/homedir): HOME, and on Windows the first of
// HOME, HOMEDRIVE+HOMEPATH and USERPROFILE that has a kubeconfig.
func kubeHome(getenv func(string) string, goos string) string {
	home := getenv("HOME")
	if goos != "windows" {
		return home
	}
	drive := ""
	if d, p := getenv("HOMEDRIVE"), getenv("HOMEPATH"); d != "" && p != "" {
		drive = d + p
	}
	profile := getenv("USERPROFILE")
	for _, h := range []string{home, drive, profile} {
		if h == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(h, ".kube", "config")); err == nil {
			return h
		}
	}
	return cmp.Or(home, profile, drive)
}

// updateKubeconfig replaces the file at path with edit of its content, under
// the lock file kubectl takes. A missing file is edited from nothing.
func updateKubeconfig(path string, edit func([]byte) ([]byte, error)) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lock := path + ".lock"
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // beside the kubeconfig the user names
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("locked: %s exists; remove it if no other program is writing the file", lock)
	}
	if err != nil {
		return err
	}
	_ = f.Close()
	defer os.Remove(lock) //nolint:errcheck // the next run names a lock that stayed
	return replaceKubeconfig(path, edit)
}

func replaceKubeconfig(path string, edit func([]byte) ([]byte, error)) error {
	target, mode, err := kubeconfigTarget(path)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(target) //nolint:gosec // the kubeconfig the user names
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	out, err := edit(raw)
	if err != nil {
		return err
	}
	if err := clientauth.WriteFile(target, out); err != nil {
		return err
	}
	return os.Chmod(target, mode)
}

// kubeconfigTarget is the file behind path, followed through symbolic links so
// that a link stays one, and the mode to leave: 0600, or what it had of it.
func kubeconfigTarget(path string) (string, os.FileMode, error) {
	target, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Lstat(path); err == nil {
			return "", 0, errors.New("a symbolic link to a missing file")
		}
		return path, 0o600, nil
	}
	if err != nil {
		return "", 0, err
	}
	st, err := os.Stat(target)
	if err != nil {
		return "", 0, err
	}
	if !st.Mode().IsRegular() {
		return "", 0, errors.New("not a regular file")
	}
	return target, st.Mode().Perm() & 0o600, nil
}
