package hostagent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// file is one file install writes, by its host path.
type file struct {
	path string
	data []byte
	mode fs.FileMode
}

// preflight checks, before any API call, that sshd accepts cfg as it is,
// sets no other TrustedUserCAKeys and serves the ed25519 host key the
// certificate will be issued for.
func preflight(ctx context.Context, env Env, cfg string) error {
	if !filepath.IsAbs(cfg) {
		return errors.New("--sshd-config must be an absolute path") // sshd and the edit must name one file
	}
	if out, err := env.run(ctx, "sshd", "-t", "-f", cfg); err != nil {
		return fmt.Errorf("sshd_config is invalid before changes: %s", output(out, err))
	}
	out, err := env.run(ctx, "sshd", "-T", "-f", cfg)
	if err != nil {
		return fmt.Errorf("sshd -T: %s", output(out, err))
	}
	return checkEffective(string(out))
}

// checkEffective checks the effective configuration sshd -T prints.
func checkEffective(out string) error {
	hostKey := false
	for line := range strings.Lines(out) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch strings.ToLower(k) {
		case "trustedusercakeys":
			if v != "none" && v != targetCAFile {
				return fmt.Errorf("sshd_config already sets TrustedUserCAKeys %s; merge it into %s", v, targetCAFile)
			}
		case "hostkey":
			hostKey = hostKey || v == HostKeyPath
		}
	}
	if !hostKey {
		return fmt.Errorf("sshd does not use %s", HostKeyPath)
	}
	return nil
}

// install writes files and, with include, the Include line into cfg, then
// checks the result with sshd -t; a failure restores every file it touched
// byte for byte, with its mode and owner, and removes the files it created.
func install(ctx context.Context, env Env, cfg string, files []file, include bool) error {
	cfgPath, err := resolve(env.path(cfg))
	if err != nil {
		return err
	}
	var paths []string
	if include { // renew leaves sshd_config alone
		paths = append(paths, cfgPath)
	}
	for i := range files {
		if files[i].path, err = resolve(env.path(files[i].path)); err != nil {
			return err
		}
		paths = append(paths, files[i].path)
	}
	snap, err := take(env.path(Dir), paths)
	if err != nil {
		return err
	}
	if err := write(cfgPath, files, include); err != nil {
		return errors.Join(err, snap.restore())
	}
	if out, err := env.run(ctx, "sshd", "-t", "-f", cfg); err != nil {
		if rerr := snap.restore(); rerr != nil {
			return fmt.Errorf("sshd -t failed: %s; rollback failed: %w", output(out, err), rerr)
		}
		return fmt.Errorf("sshd -t failed, changes rolled back: %s", output(out, err))
	}
	return nil
}

// write creates the werbot directory, writes files and, with include, puts
// IncludeLine first in the sshd config at cfgPath when it is not there yet.
func write(cfgPath string, files []file, include bool) error {
	for _, f := range files {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil { //nolint:gosec // readable like /etc/ssh; holds no secret
			return err
		}
		if err := writeAtomic(f.path, f.data, f.mode); err != nil {
			return err
		}
	}
	if !include {
		return nil
	}
	fi, err := os.Stat(cfgPath)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(cfgPath) //nolint:gosec // the sshd config root runs werbot host enroll with
	if err != nil || hasInclude(string(b)) {
		return err
	}
	return writeAtomic(cfgPath, append([]byte(IncludeLine+"\n"), b...), fi.Mode().Perm())
}

func hasInclude(cfg string) bool {
	for line := range strings.Lines(cfg) {
		if strings.TrimSpace(line) == IncludeLine {
			return true
		}
	}
	return false
}

// reload makes sshd read the new files: systemctl reload, never restart.
// With --no-restart or without systemd running it prints a hint instead.
func reload(ctx context.Context, env Env, noRestart bool) error {
	if noRestart || !booted(env) {
		fmt.Fprintln(env.out(), "reload sshd to apply")
		return nil
	}
	if _, err := env.run(ctx, "systemctl", "reload", "sshd"); err == nil {
		return nil
	}
	if out, err := env.run(ctx, "systemctl", "reload", "ssh"); err != nil {
		return fmt.Errorf("reload sshd: %s", output(out, err))
	}
	return nil
}

// saved is a file as it was before install.
type saved struct {
	path    string
	data    []byte
	mode    fs.FileMode
	existed bool
}

// snapshot is what install restores on failure.
type snapshot struct {
	files      []saved
	dir        string
	dirExisted bool
}

func take(dir string, paths []string) (*snapshot, error) {
	s := &snapshot{dir: dir}
	if _, err := os.Stat(dir); err == nil {
		s.dirExisted = true
	}
	for _, p := range paths {
		fi, err := os.Stat(p)
		if errors.Is(err, fs.ErrNotExist) {
			s.files = append(s.files, saved{path: p})
			continue
		}
		if err != nil {
			return nil, err
		}
		b, err := os.ReadFile(p) //nolint:gosec // host paths of werbot and the sshd config
		if err != nil {
			return nil, err
		}
		s.files = append(s.files, saved{path: p, data: b, mode: fi.Mode().Perm(), existed: true})
	}
	return s, nil
}

func (s *snapshot) restore() error {
	var errs []error
	for _, f := range s.files {
		if f.existed {
			errs = append(errs, writeAtomic(f.path, f.data, f.mode))
		} else if err := os.Remove(f.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if !s.dirExisted {
		_ = os.Remove(s.dir) // only when empty: a file of someone else stays
	}
	return errors.Join(errs...)
}

// writeAtomic replaces path through a temporary file in the same directory,
// keeping the owner of the file it replaces.
func writeAtomic(path string, data []byte, mode fs.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) //nolint:errcheck // gone after the rename
	if old, err := os.Stat(path); err == nil {
		if err := keepOwner(f, old); err != nil {
			_ = f.Close()
			return err
		}
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Chmod(mode), f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// resolve follows symlinks, so a rename replaces the file and keeps the link.
func resolve(path string) (string, error) {
	r, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		return path, nil
	}
	return r, err
}

// output is the trimmed command output, or the error when there is none.
func output(out []byte, err error) string {
	if s := strings.TrimSpace(string(out)); s != "" {
		return s
	}
	return err.Error()
}
