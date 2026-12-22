package orglife

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var sessionOfA = uuid.MustParse(exampleSession)

func exportHead(skipped ...SkippedRecording) ExportManifest {
	return ExportManifest{OrgID: uuid.MustParse("0190a8e2-7c3b-7def-8123-456789abcd00"), SchemaVersion: 863,
		CreatedAt: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC), SkippedRecordings: skipped}
}

func content(s string) func(io.Writer) error {
	return func(w io.Writer) error {
		_, err := io.WriteString(w, s)
		return err
	}
}

// chunksOf gives each of gz to add and then returns err.
func chunksOf(err error, gz ...string) func(func(int, []byte) error) error {
	return func(add func(int, []byte) error) error {
		for seq, c := range gz {
			if err := add(seq, []byte(c)); err != nil {
				return fmt.Errorf("chunk %d: %w", seq, err)
			}
		}
		return err
	}
}

// recordingManifest is the object of ManifestBody for these chunks.
func recordingManifest(sessionID uuid.UUID, gz ...string) []byte {
	return fmt.Appendf(nil, `{"version":1,"manifest":{"bytes":%d,"chunks":%d,"final_hash":"00","session_id":%q},"signature":"AA==","public_key":"AA=="}`,
		len(strings.Join(gz, "")), len(gz), sessionID)
}

// testArchive is an archive of exportOfA that writes to the buffer.
func testArchive(t testing.TB, tmpDir string) (*archive, *bytes.Buffer) {
	t.Helper()
	var stored bytes.Buffer
	return newArchive(&stored, exportAEAD(t, 1), exportOfA, tmpDir), &stored
}

// opened is the tar.gz of a stored export.
func opened(t testing.TB, stored io.Reader) io.Reader {
	t.Helper()
	return openStream(stored, exportAEAD(t, 1), exportOfA)
}

// unpacked is a tar.gz: the names in order and the content of each.
func unpacked(t *testing.T, r io.Reader) (names []string, files map[string]string) {
	t.Helper()
	gz, err := gzip.NewReader(r)
	require.NoError(t, err)
	plain, err := io.ReadAll(gz)
	require.NoError(t, err)
	require.True(t, bytes.HasSuffix(plain, make([]byte, 1024)), "the end of a tar, which its reader does not ask for")
	tr, files := tar.NewReader(bytes.NewReader(plain)), map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return names, files
		}
		require.NoError(t, err)
		b, err := io.ReadAll(tr)
		require.NoError(t, err)
		assert.EqualValues(t, tar.TypeReg, h.Typeflag)
		assert.EqualValues(t, 0o600, h.Mode)
		names, files[h.Name] = append(names, h.Name), string(b)
	}
}

// verifiedManifest is manifest.json of files, whose sizes and hashes fit.
func verifiedManifest(t *testing.T, files map[string]string) ExportManifest {
	t.Helper()
	m, err := ReadExportManifest(strings.NewReader(files["manifest.json"]))
	require.NoError(t, err)
	for _, f := range m.Files {
		got, ok := files[f.Path]
		require.True(t, ok, f.Path)
		sum := sha256.Sum256([]byte(got))
		assert.Equal(t, hex.EncodeToString(sum[:]), f.SHA256, f.Path)
		assert.EqualValues(t, len(got), f.Bytes, f.Path)
	}
	return m
}

// TestArchive: an export through the encrypted stream and back. Its manifest is
// the last file and lists the others but the chunks; no temporary file is left,
// not even while one is written.
func TestArchive(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	unnamed := func() {
		entries, err := os.ReadDir(tmp)
		require.NoError(t, err)
		assert.Empty(t, entries)
	}
	ar, stored := testArchive(t, tmp)
	big := string(noise(1, 3*segmentSize))
	require.NoError(t, ar.add("tables/grants.ndjson", func(w io.Writer) error {
		_, err := io.WriteString(w, big)
		unnamed()
		return err
	}))
	require.NoError(t, ar.add("tables/empty.ndjson", content("")))
	require.NoError(t, ar.addRecording(sessionOfA, recordingManifest(sessionOfA, "zero", "one", ""), chunksOf(nil, "zero", "one", "")))
	unnamed()
	require.NoError(t, ar.close(exportHead(), 0))
	unnamed()

	names, files := unpacked(t, opened(t, stored))
	dir := "recordings/" + exampleSession
	assert.Equal(t, []string{"tables/grants.ndjson", "tables/empty.ndjson",
		dir + "/manifest.json", dir + "/00000000.gz", dir + "/00000001.gz", dir + "/00000002.gz", "README.md", "manifest.json"}, names)
	assert.True(t, files["tables/grants.ndjson"] == big)
	assert.Equal(t, "zero", files[dir+"/00000000.gz"])
	assert.Equal(t, "one", files[dir+"/00000001.gz"])
	m := verifiedManifest(t, files)
	var listed []string
	for _, f := range m.Files {
		listed = append(listed, f.Path)
	}
	assert.Equal(t, []string{"tables/grants.ndjson", "tables/empty.ndjson", dir + "/manifest.json", "README.md"}, listed)
	assert.True(t, m.Complete)
	assert.Equal(t, exportHead().OrgID, m.OrgID)
	assert.Contains(t, files["README.md"], "No recording was skipped (`complete` is `true` in `manifest.json`). "+
		"Recordings of sessions that were still running at 2026-12-22T10:00:00Z (`created_at`) are not in the archive. "+
		"Not every session has a recording: see [What is not in the archive](#what-is-not-in-the-archive).\n")
	assert.NotContains(t, files["README.md"], "not complete.")
	assert.NotContains(t, files["README.md"], readmeStatus)
}

// TestArchiveSkipped: an export with skipped recordings says in both files that it
// is not complete, also when the caller claims the opposite.
func TestArchiveSkipped(t *testing.T) {
	t.Parallel()
	ar, stored := testArchive(t, t.TempDir())
	damaged := errors.New("damaged")
	require.ErrorIs(t, ar.addRecording(sessionOfA, recordingManifest(sessionOfA, "zero"), chunksOf(damaged, "zero")), damaged)
	other := uuid.New()
	require.NoError(t, ar.addRecording(other, recordingManifest(other, "zero"), chunksOf(nil, "zero")), "the archive goes on")
	head := exportHead(SkippedRecording{sessionOfA, SkipChainMismatch})
	head.Complete = true
	require.NoError(t, ar.close(head, 3))

	names, files := unpacked(t, opened(t, stored))
	assert.Equal(t, []string{"recordings/" + other.String() + "/manifest.json", "recordings/" + other.String() + "/00000000.gz", "README.md", "manifest.json"}, names,
		"nothing of the skipped recording")
	m := verifiedManifest(t, files)
	assert.False(t, m.Complete)
	assert.Equal(t, head.SkippedRecordings, m.SkippedRecordings)
	assert.Contains(t, files["README.md"], "**This export is not complete. Recordings missing: 1.**")
	assert.NotContains(t, files["README.md"], "No recording was skipped")
	assert.Contains(t, files["README.md"], "(`created_at`) are not in the archive. Their number: 3. Not every session has a recording: see [What")
}

// TestReadmeNamesReasons: README.md explains every reason and only these.
func TestReadmeNamesReasons(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 1, strings.Count(readme, readmeStatus))
	_, table, ok := strings.Cut(readme, "| Reason | Meaning |\n| --- | --- |\n")
	require.True(t, ok)
	table, _, _ = strings.Cut(table, "\n\n")
	rows := strings.Split(table, "\n")
	require.Len(t, rows, 5)
	for i, reason := range []string{SkipStorageRemoved, SkipKeyLost, SkipChunkMissing, SkipChainMismatch, SkipNotFinished} {
		assert.True(t, strings.HasPrefix(rows[i], "| `"+reason+"` |"), rows[i])
	}
}
