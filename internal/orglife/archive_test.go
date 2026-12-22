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

// unpacked is a tar.gz: the names in order and the content of each.
func unpacked(t *testing.T, r io.Reader) (names []string, files map[string]string) {
	t.Helper()
	gz, err := gzip.NewReader(r)
	require.NoError(t, err)
	tr, files := tar.NewReader(gz), map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			_, err = io.ReadAll(gz)
			require.NoError(t, err)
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
	tmp, a := t.TempDir(), exportAEAD(t, 1)
	unnamed := func() {
		entries, err := os.ReadDir(tmp)
		require.NoError(t, err)
		assert.Empty(t, entries)
	}
	var stored bytes.Buffer
	seal := sealStream(&stored, a, exportOfA)
	ar := newArchive(seal, tmp)
	big := string(noise(1, 3*segmentSize))
	require.NoError(t, ar.add("tables/grants.ndjson", func(w io.Writer) error {
		_, err := io.WriteString(w, big)
		unnamed()
		return err
	}))
	require.NoError(t, ar.add("tables/empty.ndjson", content("")))
	require.NoError(t, ar.addRecording(sessionOfA, []byte(`{"version":1}`), chunksOf(nil, "zero", "one", "")))
	unnamed()
	require.NoError(t, ar.close(exportHead()))
	require.NoError(t, seal.Close())
	unnamed()

	names, files := unpacked(t, openStream(&stored, a, exportOfA))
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
	assert.Contains(t, files["README.md"], "No recording was skipped")
	assert.NotContains(t, files["README.md"], "not complete.")
	assert.NotContains(t, files["README.md"], readmeStatus)
}

// TestArchiveSkipped: an export with skipped recordings says in both files that it
// is not complete, also when the caller claims the opposite.
func TestArchiveSkipped(t *testing.T) {
	var out bytes.Buffer
	ar := newArchive(&out, t.TempDir())
	damaged := errors.New("damaged")
	require.ErrorIs(t, ar.addRecording(sessionOfA, []byte("m"), chunksOf(damaged, "zero")), damaged)
	other := uuid.New()
	require.NoError(t, ar.addRecording(other, []byte("m"), chunksOf(nil, "zero")), "the archive goes on")
	head := exportHead(SkippedRecording{sessionOfA, SkipChainMismatch})
	head.Complete = true
	require.NoError(t, ar.close(head))

	names, files := unpacked(t, &out)
	assert.Equal(t, []string{"recordings/" + other.String() + "/manifest.json", "recordings/" + other.String() + "/00000000.gz", "README.md", "manifest.json"}, names,
		"nothing of the skipped recording")
	m := verifiedManifest(t, files)
	assert.False(t, m.Complete)
	assert.Equal(t, head.SkippedRecordings, m.SkippedRecordings)
	assert.Contains(t, files["README.md"], "**This export is not complete. Recordings missing: 1.**")
	assert.NotContains(t, files["README.md"], "No recording was skipped")
}

// TestReadmeNamesReasons: README.md explains every reason and only these.
func TestReadmeNamesReasons(t *testing.T) {
	assert.Equal(t, 1, strings.Count(readme, readmeStatus))
	_, table, ok := strings.Cut(readme, "| Reason | Meaning |\n| --- | --- |\n")
	require.True(t, ok)
	table, _, _ = strings.Cut(table, "\n\n")
	rows := strings.Split(table, "\n")
	require.Len(t, rows, 4)
	for i, reason := range []string{SkipStorageRemoved, SkipKeyLost, SkipChunkMissing, SkipChainMismatch} {
		assert.True(t, strings.HasPrefix(rows[i], "| `"+reason+"` |"), rows[i])
	}
}

// TestArchiveStops: after an error that is not one of a recording the archive
// takes nothing more and has no end.
func TestArchiveStops(t *testing.T) {
	gone := errors.New("database is gone")
	for name, c := range map[string]struct {
		do   func(*archive) error
		want string
	}{
		"write fails": {func(a *archive) error {
			return a.add("tables/b.ndjson", func(w io.Writer) error { return errors.Join(content("half")(w), gone) })
		}, gone.Error()},
		"chunk outside addRecording": {func(a *archive) error {
			return a.add("recordings/"+exampleSession+"/00000000.gz", content("x"))
		}, "is not added as a recording"},
		"chunk out of order": {func(a *archive) error {
			return a.addRecording(sessionOfA, []byte("m"), func(add func(int, []byte) error) error { return add(1, []byte("x")) })
		}, "chunk 1 of recording " + exampleSession + " after 0 chunks"},
		"chunk out of order, error dropped": {func(a *archive) error {
			return a.addRecording(sessionOfA, []byte("m"), func(add func(int, []byte) error) error { _ = add(1, []byte("x")); return nil })
		}, "after 0 chunks"},
		"no temporary directory": {func(a *archive) error {
			a.tmpDir += "/none"
			return a.addRecording(sessionOfA, []byte("m"), chunksOf(nil, "zero"))
		}, "no such file"},
		"too many files": {func(a *archive) error {
			a.room = 100
			return a.add("tables/b.ndjson", content("x"))
		}, errTooLarge.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			ar := newArchive(&out, t.TempDir())
			require.NoError(t, ar.add("tables/a.ndjson", content("a")))
			err := c.do(ar)
			require.ErrorContains(t, err, c.want)
			require.Equal(t, err, ar.add("tables/c.ndjson", content("c")))
			require.Equal(t, err, ar.addRecording(sessionOfA, nil, chunksOf(nil)))
			require.Equal(t, err, ar.close(exportHead()))
			require.NoError(t, errors.Join(ar.tar.Flush(), ar.gz.Flush()))
			gz, err := gzip.NewReader(&out)
			require.NoError(t, err)
			got, err := io.ReadAll(gz)
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			assert.NotContains(t, string(got), "half")
		})
	}
}

// TestArchiveStorageFails: an error of the storage reaches the caller at the
// latest from close.
func TestArchiveStorageFails(t *testing.T) {
	gone := errors.New("storage is gone")
	ar := newArchive(&failingWriter{n: 2, err: gone}, t.TempDir())
	err := ar.add("tables/a.ndjson", content(string(noise(1, segmentSize))))
	require.ErrorIs(t, err, gone)
	require.ErrorIs(t, ar.close(exportHead()), gone)

	ar = newArchive(&failingWriter{n: 1, err: gone}, t.TempDir())
	require.ErrorIs(t, ar.close(exportHead()), gone)
}

// TestArchiveCloseChecks: close refuses what ReadExportManifest would refuse.
func TestArchiveCloseChecks(t *testing.T) {
	for name, do := range map[string]func(*archive) error{
		"path twice": func(a *archive) error {
			return errors.Join(a.add("tables/a.ndjson", content("")), a.add("tables/a.ndjson", content("")), a.close(exportHead()))
		},
		"wrong path":      func(a *archive) error { return errors.Join(a.add("../a", content("")), a.close(exportHead())) },
		"no organization": func(a *archive) error { return a.close(ExportManifest{SchemaVersion: 1, CreatedAt: time.Now()}) },
		"another reason":  func(a *archive) error { return a.close(exportHead(SkippedRecording{sessionOfA, "gone"})) },
		"skipped and added": func(a *archive) error {
			return errors.Join(a.addRecording(sessionOfA, []byte("m"), chunksOf(nil, "x")), a.close(exportHead(SkippedRecording{sessionOfA, SkipKeyLost})))
		},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			require.Error(t, do(newArchive(&out, t.TempDir())))
		})
	}
}
