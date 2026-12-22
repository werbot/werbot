package orglife

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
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

// readme is README.md of an archive; readmeStatus is the place for whether
// recordings were skipped.
//
//go:embed README.export.md
var readme string

const readmeStatus = "<!-- status -->"

// archive writes the tar.gz of an export. A tar entry begins with its size, so
// the content of one goes through a temporary file first; there is one at a time.
type archive struct {
	tmpDir string
	gz     *gzip.Writer
	tar    *tar.Writer
	files  []ExportFile
	room   int64 // bytes that are left for files in manifest.json
	err    error // the first failure; the archive cannot be used after it
}

func newArchive(dst io.Writer, tmpDir string) *archive {
	gz := gzip.NewWriter(dst)
	return &archive{tmpDir: tmpDir, gz: gz, tar: tar.NewWriter(gz), room: maxManifest}
}

// add adds the file path with what write writes. An error of write or of the
// archive ends the archive: nothing of that file is in it, and every call after
// it fails. Recordings go through addRecording.
func (a *archive) add(path string, write func(io.Writer) error) error {
	if a.err == nil && strings.HasPrefix(path, recordingsDir) {
		a.err = fmt.Errorf("orglife: archive: %s is not added as a recording", path)
	}
	if a.err == nil {
		a.err = a.addListed(path, write)
	}
	return a.err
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

// addRecording adds a finished recording: manifest, the object that
// session.Recordings.ManifestBody returns, and the chunks that chunks gives to
// add in order. Only the manifest is listed; it covers the chunks.
//
// Nothing is in the archive before chunks returned nil. Its error is returned as
// it is and does not end the archive, so the caller can list the recording as
// skipped. An error of the archive itself ends it, as in add.
func (a *archive) addRecording(sessionID uuid.UUID, manifest []byte, chunks func(add func(seq int, gz []byte) error) error) error {
	if a.err != nil {
		return a.err
	}
	tmp, err := a.temp()
	if err != nil {
		a.err = err
		return a.err
	}
	defer func() { _ = tmp.Close() }()
	var sizes []int64
	err = chunks(func(seq int, gz []byte) error {
		if seq != len(sizes) {
			a.err = fmt.Errorf("orglife: archive: chunk %d of recording %s after %d chunks", seq, sessionID, len(sizes))
		} else if _, err := tmp.Write(gz); err != nil {
			a.err = fmt.Errorf("orglife: archive: %w", err)
		}
		sizes = append(sizes, int64(len(gz)))
		return a.err
	})
	if a.err != nil {
		return a.err
	}
	if err != nil {
		return err
	}
	a.err = a.storeRecording(sessionID, manifest, tmp, sizes)
	return a.err
}

func (a *archive) storeRecording(sessionID uuid.UUID, manifest []byte, chunks *os.File, sizes []int64) error {
	err := a.addListed(recordingPath(sessionID, manifestName), func(w io.Writer) error {
		_, err := w.Write(manifest)
		return err
	})
	if err != nil {
		return err
	}
	if _, err := chunks.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("orglife: archive: %w", err)
	}
	for seq, size := range sizes {
		if err := a.entry(recordingPath(sessionID, fmt.Sprintf("%08d.gz", seq)), chunks, size); err != nil {
			return fmt.Errorf("orglife: archive: chunk %d of recording %s: %w", seq, sessionID, err)
		}
	}
	return nil
}

// close writes README.md and then manifest.json, and ends the archive; it does
// not close dst. The caller sets OrgID, SchemaVersion, CreatedAt and
// SkippedRecordings of m, the rest follows from the archive.
func (a *archive) close(m ExportManifest) error {
	m.Format, m.Version, m.Complete = exportFormat, exportVersion, len(m.SkippedRecordings) == 0
	if err := a.add(readmeName, func(w io.Writer) error {
		_, err := io.WriteString(w, strings.Replace(readme, readmeStatus, status(len(m.SkippedRecordings)), 1))
		return err
	}); err != nil {
		return err
	}
	m.Files = a.files
	a.err = a.finish(&m)
	return a.err
}

func (a *archive) finish(m *ExportManifest) error {
	if err := m.check(); err != nil {
		return fmt.Errorf("orglife: export manifest: %w", err)
	}
	f, err := a.store(manifestName, func(w io.Writer) error { return json.MarshalWrite(w, m) })
	if err != nil {
		return fmt.Errorf("orglife: archive %s: %w", manifestName, err)
	}
	if f.Bytes > maxManifest {
		return errTooLarge
	}
	return errors.Join(a.tar.Close(), a.gz.Close())
}

// status is the first thing that README.md says.
func status(skipped int) string {
	if skipped == 0 {
		return "No recording was skipped (`complete` is `true` in `manifest.json`)."
	}
	return fmt.Sprintf("**This export is not complete. Recordings missing: %d.** They are listed with a reason in `skipped_recordings` of `manifest.json`, where `complete` is `false`. See [Skipped recordings](#skipped-recordings).", skipped)
}

// store writes the file path to the archive and returns its entry in the manifest.
func (a *archive) store(path string, write func(io.Writer) error) (f ExportFile, err error) {
	tmp, err := a.temp()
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

// temp returns a new file of mode 0600 that has no name any more: whatever ends
// the server, nothing of the export stays on the disk.
func (a *archive) temp() (*os.File, error) {
	f, err := os.CreateTemp(a.tmpDir, "werbot-export-*")
	if err != nil {
		return nil, fmt.Errorf("orglife: archive: %w", err)
	}
	if err := os.Remove(f.Name()); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("orglife: archive: %w", err)
	}
	return f, nil
}
