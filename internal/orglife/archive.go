package orglife

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/cipher"
	"crypto/sha256"
	_ "embed" // README.export.md
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// readme is README.md of an archive; readmeStatus is the place for what is not in
// this one.
//
//go:embed README.export.md
var readme string

const readmeStatus = "<!-- status -->"

// archive writes an export: a tar.gz in the segments of sealStream. A tar entry
// begins with its size, so the content of one goes through a temporary file first.
// There is one at a time, and while a recording is added a second one for its
// manifest: the largest file and the largest recording must fit on the disk.
//
// Only close ends the export. One that failed before has no last segment, so it
// never opens as a whole.
type archive struct {
	tmpDir string
	temp   func(dir string) (tempFile, error) // namelessFile
	stream io.WriteCloser
	gz     *gzip.Writer
	tar    *tar.Writer
	files  []ExportFile
	paths  map[string]struct{}    // taken, by a file or for one that close writes
	failed map[uuid.UUID]struct{} // recordings that addRecording was called for and does not have
	room   int64                  // bytes that are left for files in manifest.json
	err    error                  // the first failure; the archive cannot be used after it

	progress *exportProgress // of the recordings
}

// newArchive returns the archive of the export exportID, sealed with a, the AEAD
// of orgkey for it. It writes to dst and does not close it.
func newArchive(dst io.Writer, a cipher.AEAD, exportID uuid.UUID, tmpDir string) *archive {
	stream := sealStream(dst, a, exportID)
	gz := gzip.NewWriter(stream)
	return &archive{tmpDir: tmpDir, temp: namelessFile, stream: stream, gz: gz, tar: tar.NewWriter(gz), room: maxManifest,
		paths: map[string]struct{}{readmeName: {}, manifestName: {}}, failed: map[uuid.UUID]struct{}{},
		progress: &exportProgress{stop: func() {}}}
}

// add adds the file path with what write writes. An error of write or of the
// archive ends the archive: nothing of that file is in it, and every call after
// it fails. Recordings go through addRecording.
func (a *archive) add(path string, write func(io.Writer) error) error {
	if a.err == nil && strings.HasPrefix(path, recordingsDir) {
		a.err = fmt.Errorf("orglife: archive: %s is not added as a recording", path)
	}
	if a.err == nil {
		a.err = a.take(path)
	}
	if a.err == nil {
		a.err = a.addListed(path, write)
	}
	return a.err
}

// take reserves path before the work for it begins.
func (a *archive) take(path string) error {
	if err := errors.Join(checkPath(path), addNew(a.paths, path)); err != nil {
		return fmt.Errorf("orglife: archive: %w", err)
	}
	return nil
}

// addListed stores a file and lists it in the manifest.
func (a *archive) addListed(path string, write func(io.Writer) error) error {
	f, err := a.store(path, write)
	if err != nil {
		return fmt.Errorf("orglife: archive %s: %w", path, err)
	}
	a.files = append(a.files, f)
	a.room -= int64(len(`{"path":"","bytes":,"sha256":""},`) + len(f.Path) + len(strconv.FormatInt(f.Bytes, 10)) + len(f.SHA256))
	if a.room < 0 {
		return errTooLarge
	}
	return nil
}

// close writes README.md and then manifest.json, and ends the export. The caller
// sets OrgID, SchemaVersion, CreatedAt and SkippedRecordings of m, the rest
// follows from the archive. running is the number of recordings whose sessions
// still ran at CreatedAt, 0 also when it is not known; README.md names it.
func (a *archive) close(m ExportManifest, running int) error {
	if a.err == nil {
		a.err = a.finish(&m, running)
	}
	return a.err
}

func (a *archive) finish(m *ExportManifest, running int) error {
	m.Format, m.Version, m.Complete = exportFormat, exportVersion, len(m.SkippedRecordings) == 0
	if err := a.addListed(readmeName, func(w io.Writer) error {
		_, err := io.WriteString(w, strings.Replace(readme, readmeStatus, status(m, running), 1))
		return err
	}); err != nil {
		return err
	}
	m.Files = a.files
	if err := errors.Join(m.check(), a.checkFailed(m.SkippedRecordings)); err != nil {
		return fmt.Errorf("orglife: export manifest: %w", err)
	}
	f, err := a.store(manifestName, func(w io.Writer) error { return json.MarshalWrite(w, m) })
	if err != nil {
		return fmt.Errorf("orglife: archive %s: %w", manifestName, err)
	}
	if f.Bytes > maxManifest {
		return errTooLarge
	}
	for _, end := range []io.Closer{a.tar, a.gz, a.stream} {
		if err := end.Close(); err != nil {
			return fmt.Errorf("orglife: archive: %w", err)
		}
	}
	return nil
}

// checkFailed wants every recording that could not be added in skipped.
func (a *archive) checkFailed(skipped []SkippedRecording) error {
	for _, s := range skipped {
		delete(a.failed, s.SessionID)
	}
	for id := range a.failed {
		return fmt.Errorf("recording %s was not added and is not listed as skipped", id)
	}
	return nil
}

// status is the first thing that README.md says.
func status(m *ExportManifest, running int) string {
	s := "No recording was skipped (`complete` is `true` in `manifest.json`)."
	if n := len(m.SkippedRecordings); n > 0 {
		s = fmt.Sprintf("**This export is not complete. Recordings missing: %d.** They are listed with a reason in `skipped_recordings` of `manifest.json`, where `complete` is `false`. See [Skipped recordings](#skipped-recordings).", n)
	}
	s += " Recordings of sessions that were still running at " + m.CreatedAt.UTC().Format(time.RFC3339) + " (`created_at`) are not in the archive"
	if running > 0 {
		s += fmt.Sprintf(". Their number: %d", running)
	}
	return s + ". Not every session has a recording: see [What is not in the archive](#what-is-not-in-the-archive)."
}

// store writes the file path to the archive and returns its entry in the manifest.
func (a *archive) store(path string, write func(io.Writer) error) (f ExportFile, err error) {
	tmp, err := a.temp(a.tmpDir)
	if err != nil {
		return f, err
	}
	defer func() { _ = tmp.Close() }()
	h := sha256.New()
	buf := bufio.NewWriter(io.MultiWriter(tmp, h))
	if err := write(buf); err != nil {
		return f, err
	}
	if err := buf.Flush(); err != nil {
		return f, err
	}
	size, err := tmp.Seek(0, io.SeekCurrent)
	if err != nil {
		return f, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return f, err
	}
	return ExportFile{Path: path, Bytes: size, SHA256: hex.EncodeToString(h.Sum(nil))}, a.entry(path, tmp, size)
}

// entry writes the next size bytes of r as the file path.
func (a *archive) entry(path string, r io.Reader, size int64) error {
	if err := a.tar.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: path, Size: size, Mode: 0o600, ModTime: time.Now()}); err != nil {
		return err
	}
	_, err := io.CopyN(a.tar, r, size)
	return err
}

// tempFile is the content of one file or recording before it goes into the archive.
type tempFile interface {
	io.ReadWriteSeeker
	io.Closer
}

// namelessFile returns a new file of mode 0600 in dir that has no name any more:
// whatever ends the server, nothing of the export stays on the disk.
func namelessFile(dir string) (tempFile, error) {
	f, err := os.CreateTemp(dir, "werbot-export-*")
	if err != nil {
		return nil, fmt.Errorf("orglife: archive: %w", err)
	}
	if err := os.Remove(f.Name()); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("orglife: archive: %w", err)
	}
	return f, nil
}
