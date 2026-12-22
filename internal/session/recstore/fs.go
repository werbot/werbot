// Package recstore holds the file system and S3 implementations of session.RecordingStore.
package recstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

func checkKey(orgID, sessionID uuid.UUID, seq int) error {
	if orgID == uuid.Nil || sessionID == uuid.Nil || seq < 0 {
		return fmt.Errorf("recording chunk: invalid key (org %s, session %s, seq %d)", orgID, sessionID, seq)
	}
	return nil
}

// FS stores chunks as files under root; every path is confined with os.Root.
type FS struct{ root, prefix string }

// NewFS returns an FS store rooted at root; the directory is created on first Put.
func NewFS(root string) *FS { return &FS{root: root} }

// Key is the object key of chunk seq under the prefix of the store.
func (f *FS) Key(orgID, sessionID uuid.UUID, seq int) string {
	return f.prefix + session.ChunkKey(orgID, sessionID, seq)
}

// ManifestKey is the object key of the manifest under the prefix of the store.
func (f *FS) ManifestKey(orgID, sessionID uuid.UUID) string {
	return f.prefix + session.ManifestKey(orgID, sessionID)
}

// WithPrefix is the store with prefix put before every key.
func (f *FS) WithPrefix(prefix string) Bucket { return &FS{root: f.root, prefix: f.prefix + prefix} }

// Put writes the chunk to a temp file, syncs it and renames it over the final
// name. The file system keeps no versions: the version is "".
func (f *FS) Put(_ context.Context, orgID, sessionID uuid.UUID, seq int, gz []byte) (string, error) {
	if err := checkKey(orgID, sessionID, seq); err != nil {
		return "", err
	}
	_, err := f.write(f.Key(orgID, sessionID, seq), bytes.NewReader(gz))
	return "", err
}

// PutManifest writes manifest.json of the session like a chunk.
func (f *FS) PutManifest(_ context.Context, orgID, sessionID uuid.UUID, body []byte) (string, error) {
	if err := checkKey(orgID, sessionID, 0); err != nil {
		return "", err
	}
	_, err := f.write(f.ManifestKey(orgID, sessionID), bytes.NewReader(body))
	return "", err
}

func (f *FS) write(key string, body io.Reader) (size int64, err error) {
	if err = os.MkdirAll(f.root, 0o700); err != nil {
		return 0, fmt.Errorf("recordings dir: %w", err)
	}
	r, err := os.OpenRoot(f.root)
	if err != nil {
		return 0, fmt.Errorf("recordings dir: %w", err)
	}
	defer r.Close()

	dir := path.Dir(key)
	if err = r.MkdirAll(dir, 0o700); err != nil {
		return 0, fmt.Errorf("recording object %s: %w", key, err)
	}
	tmp := path.Join(dir, "."+uuid.NewString()+".tmp")
	w, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, fmt.Errorf("recording object %s: %w", key, err)
	}
	size, err = io.Copy(w, body)
	if err == nil {
		err = w.Sync()
	}
	err = errors.Join(err, w.Close())
	if err == nil {
		err = r.Rename(tmp, key)
	}
	if err != nil {
		_ = r.Remove(tmp)
		return 0, fmt.Errorf("recording object %s: %w", key, err)
	}
	if err = syncDir(r, dir); err != nil { // makes the rename durable: the gateway drops its copy on success
		return 0, fmt.Errorf("recording object %s: %w", key, err)
	}
	return size, nil
}

func syncDir(r *os.Root, name string) error {
	d, err := r.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// Get opens the chunk file; the version is ignored, a missing file wraps fs.ErrNotExist.
func (f *FS) Get(_ context.Context, orgID, sessionID uuid.UUID, seq int, _ string) (io.ReadCloser, error) {
	if err := checkKey(orgID, sessionID, seq); err != nil {
		return nil, err
	}
	return f.open(f.Key(orgID, sessionID, seq))
}

func (f *FS) open(key string) (io.ReadCloser, error) {
	r, err := os.OpenRoot(f.root)
	if err != nil {
		return nil, fmt.Errorf("recordings dir: %w", err)
	}
	defer r.Close()
	file, err := r.Open(key)
	if err != nil {
		return nil, fmt.Errorf("recording chunk %s: %w", key, err)
	}
	return file, nil
}

// Delete removes the whole session directory <org>/<session> through the
// root; the file system keeps no versions, so the object list is not needed.
func (f *FS) Delete(_ context.Context, orgID, sessionID uuid.UUID, _ []recordings.Object) error {
	if err := checkKey(orgID, sessionID, 0); err != nil {
		return err
	}
	r, err := os.OpenRoot(f.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("recordings dir: %w", err)
	}
	defer r.Close()
	dir := path.Dir(f.Key(orgID, sessionID, 0))
	if err = r.RemoveAll(dir); err != nil {
		return fmt.Errorf("recording %s: %w", dir, err)
	}
	return nil
}

// PutObject streams r into key like a chunk: nothing is visible until r ends.
func (f *FS) PutObject(_ context.Context, key string, r io.Reader) (int64, error) {
	full, err := objectKey(f.prefix, key)
	if err != nil {
		return 0, err
	}
	return f.write(full, r)
}

// GetObject opens key; a missing file wraps fs.ErrNotExist.
func (f *FS) GetObject(_ context.Context, key string) (io.ReadCloser, error) {
	full, err := objectKey(f.prefix, key)
	if err != nil {
		return nil, err
	}
	return f.open(full)
}

// DeleteObject removes the file of key; a missing one is nil.
func (f *FS) DeleteObject(_ context.Context, key string) error {
	full, err := objectKey(f.prefix, key)
	if err != nil {
		return err
	}
	r, err := os.OpenRoot(f.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("recordings dir: %w", err)
	}
	defer r.Close()
	if err = r.Remove(full); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("recording object %s: %w", full, err)
	}
	return nil
}

// DeletePrefix removes the directory of prefix and returns the number of files
// it held. Nothing is removed unless the whole of it could be listed; a link on
// the way to it is refused and links inside it are removed, never followed. The
// file system has no locks, and ctx does not stop the removal.
func (f *FS) DeletePrefix(_ context.Context, prefix string) (deleted, locked int, err error) {
	full, _, err := deletablePrefix(f.prefix, prefix)
	if err != nil {
		return 0, 0, err
	}
	r, err := os.OpenRoot(f.root)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("recordings dir: %w", err)
	}
	defer r.Close()
	dir := strings.TrimSuffix(full, "/")
	if ok, err := directory(r, dir); !ok {
		return 0, 0, err
	}
	err = fs.WalkDir(r.FS(), dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			deleted++
		}
		return err
	})
	if err == nil {
		err = r.RemoveAll(dir)
	}
	if err != nil {
		return 0, 0, fmt.Errorf("recstore: delete prefix %s: %w", full, err)
	}
	return deleted, 0, nil
}

// directory reports whether dir is a directory under r; false with a nil error
// means it is missing. A link or a file on the way to it is an error.
func directory(r *os.Root, dir string) (bool, error) {
	at := ""
	for part := range strings.SplitSeq(dir, "/") {
		at = path.Join(at, part)
		info, err := r.Lstat(at)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("recstore: %s: %w", at, err)
		}
		if !info.IsDir() {
			return false, fmt.Errorf("recstore: %s is not a directory", at)
		}
	}
	return true, nil
}
