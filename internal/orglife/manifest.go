package orglife

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	exportFormat  = "werbot-org-export"
	exportVersion = 1
	manifestName  = "manifest.json"
	readmeName    = "README.md"
	recordingsDir = "recordings/"

	// maxManifest bounds manifest.json, and with it the number of files: each
	// takes at least 99 bytes of it.
	maxManifest = 64 << 20
)

var errTooLarge = errors.New("orglife: export too large: its manifest.json is over 64 MiB")

// ExportManifest is manifest.json of an export. Files lists every file of the
// archive but manifest.json itself and the chunks of recordings, which the
// manifest of their recording covers.
type ExportManifest struct {
	Format  string `json:"format"`
	Version int    `json:"version"`
	// Complete is true exactly when SkippedRecordings is empty. The archive sets
	// it, and ReadExportManifest refuses a manifest where the two differ.
	Complete          bool               `json:"complete"`
	OrgID             uuid.UUID          `json:"org_id"`
	SchemaVersion     int64              `json:"schema_version"`
	CreatedAt         time.Time          `json:"created_at"`
	SkippedRecordings []SkippedRecording `json:"skipped_recordings"`
	Files             []ExportFile       `json:"files"`
}

// Reasons of a SkippedRecording: a closed set, described in README.export.md.
// The last two are the words of session.Verification.
const (
	SkipStorageRemoved = "storage_removed" // its storage is not configured any more
	SkipKeyLost        = "key_lost"        // its data key is lost or was replaced
	SkipChunkMissing   = "chunk_missing"
	SkipChainMismatch  = "chain_mismatch" // damaged
)

// SkippedRecording is a finished recording that is not in the archive.
type SkippedRecording struct {
	SessionID uuid.UUID `json:"session_id"`
	Reason    string    `json:"reason"`
}

// ExportFile is one file of the archive.
type ExportFile struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"` // lowercase hex
}

// ReadExportManifest reads manifest.json of an export. It refuses one that is
// over 64 MiB, has a member it does not know or has twice, or contradicts itself.
func ReadExportManifest(r io.Reader) (ExportManifest, error) {
	var m ExportManifest
	limited := &io.LimitedReader{R: r, N: maxManifest + 1}
	err := json.UnmarshalRead(limited, &m, json.RejectUnknownMembers(true))
	switch {
	case limited.N <= 0:
		err = errTooLarge
	case err == nil && (m.SkippedRecordings == nil || m.Files == nil):
		err = errors.New("skipped_recordings or files is missing")
	case err == nil:
		err = m.check()
	}
	if err != nil {
		return ExportManifest{}, fmt.Errorf("orglife: export manifest: %w", err)
	}
	return m, nil
}

func (m *ExportManifest) check() error {
	switch {
	case m.Format != exportFormat || m.Version != exportVersion:
		return fmt.Errorf("format %q version %d is not supported", m.Format, m.Version)
	case m.OrgID == uuid.Nil || m.SchemaVersion <= 0 || m.CreatedAt.IsZero():
		return errors.New("org_id, schema_version or created_at is missing")
	case m.Complete != (len(m.SkippedRecordings) == 0):
		return fmt.Errorf("complete is %t with %d skipped recordings", m.Complete, len(m.SkippedRecordings))
	}
	return m.checkLists()
}

func (m *ExportManifest) checkLists() error {
	paths := make(map[string]struct{}, len(m.Files)+len(m.SkippedRecordings)+1)
	paths[manifestName] = struct{}{}
	for _, f := range m.Files {
		if err := errors.Join(f.check(), addNew(paths, f.Path)); err != nil {
			return err
		}
	}
	for _, s := range m.SkippedRecordings {
		if err := errors.Join(s.check(), addNew(paths, recordingPath(s.SessionID, manifestName))); err != nil {
			return err
		}
	}
	return nil
}

// addNew adds path to paths. A file is listed once, and a skipped recording has
// no file.
func addNew(paths map[string]struct{}, path string) error {
	if _, ok := paths[path]; ok {
		return fmt.Errorf("%q is listed more than once or must not be listed", path)
	}
	paths[path] = struct{}{}
	return nil
}

func recordingPath(sessionID uuid.UUID, name string) string {
	return recordingsDir + sessionID.String() + "/" + name
}

// UnmarshalJSONFrom refuses a wrong entry before the next one is read. So the
// entries that a small text can stand for, such as {}, do not fill the memory.
func (f *ExportFile) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	type entry ExportFile
	if err := json.UnmarshalDecode(dec, (*entry)(f)); err != nil {
		return err
	}
	return f.check()
}

// check wants a relative path with slashes that stays in its directory on every
// system, and has one spelling.
func (f *ExportFile) check() error {
	switch {
	case !fs.ValidPath(f.Path) || f.Path == "." || strings.ContainsAny(f.Path, `\:`):
		return fmt.Errorf("path %q is not allowed", f.Path)
	case f.Bytes < 0:
		return fmt.Errorf("%q has a negative size", f.Path)
	case len(f.SHA256) != 64 || strings.Trim(f.SHA256, "0123456789abcdef") != "":
		return fmt.Errorf("sha256 of %q is not 64 lowercase hex digits", f.Path)
	}
	return nil
}

// UnmarshalJSONFrom is that of ExportFile for a skipped recording.
func (s *SkippedRecording) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	type entry SkippedRecording
	if err := json.UnmarshalDecode(dec, (*entry)(s)); err != nil {
		return err
	}
	return s.check()
}

func (s *SkippedRecording) check() error {
	if s.SessionID == uuid.Nil {
		return errors.New("a skipped recording has no session_id")
	}
	switch s.Reason {
	case SkipStorageRemoved, SkipKeyLost, SkipChunkMissing, SkipChainMismatch:
		return nil
	}
	return fmt.Errorf("skipped recording %s has an unknown reason", s.SessionID)
}
