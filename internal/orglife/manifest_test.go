package orglife

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	exampleSHA     = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	exampleSession = "0190a8e2-7c3b-7def-8123-456789abcdef"
	exampleHead    = `"format":"werbot-org-export","version":1,"org_id":"0190a8e2-7c3b-7def-8123-456789abcd00","schema_version":863,"created_at":"2026-12-22T10:00:00Z"`
)

// exampleManifest is a manifest.json with these members after exampleHead.
func exampleManifest(complete, skipped, files string) string {
	return "{" + exampleHead + `,"complete":` + complete + `,"skipped_recordings":` + skipped + `,"files":` + files + "}"
}

func exampleFile(path string) string {
	return fmt.Sprintf(`{"path":%q,"bytes":0,"sha256":%q}`, path, exampleSHA)
}

func exampleSkip(session, reason string) string {
	return fmt.Sprintf(`{"session_id":%q,"reason":%q}`, session, reason)
}

// TestReadExportManifest: a manifest is read with every member.
func TestReadExportManifest(t *testing.T) {
	t.Parallel()
	want := ExportManifest{Format: "werbot-org-export", Version: 1, Complete: true,
		OrgID: uuid.MustParse("0190a8e2-7c3b-7def-8123-456789abcd00"), SchemaVersion: 863, CreatedAt: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
		SkippedRecordings: []SkippedRecording{}, Files: []ExportFile{{Path: "tables/grants.ndjson", SHA256: exampleSHA}}}
	got, err := ReadExportManifest(strings.NewReader(exampleManifest("true", "[]", "["+exampleFile("tables/grants.ndjson")+"]")))
	require.NoError(t, err)
	assert.Equal(t, want, got)

	want.Complete, want.Files = false, []ExportFile{}
	want.SkippedRecordings = nil
	var skipped []string
	for i, reason := range []string{"storage_removed", "key_lost", "chunk_missing", "chain_mismatch", "not_finished"} {
		id := fmt.Sprintf("%s%d", exampleSession[:35], i)
		want.SkippedRecordings = append(want.SkippedRecordings, SkippedRecording{uuid.MustParse(id), reason})
		skipped = append(skipped, exampleSkip(id, reason))
	}
	got, err = ReadExportManifest(strings.NewReader(exampleManifest("false", "["+strings.Join(skipped, ",")+"]", "[]")))
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

// TestReadExportManifestRefuses: each text differs from one that is read in one
// thing.
func TestReadExportManifestRefuses(t *testing.T) {
	t.Parallel()
	file, skip := exampleFile("tables/a.ndjson"), exampleSkip(exampleSession, SkipKeyLost)
	files := func(entries ...string) string {
		return exampleManifest("true", "[]", "["+strings.Join(entries, ",")+"]")
	}
	skips := func(entries ...string) string {
		return exampleManifest("false", "["+strings.Join(entries, ",")+"]", "[]")
	}
	for _, control := range []string{files(file), skips(skip), files(exampleFile("recordings/" + exampleSession + "/manifest.json"))} {
		_, err := ReadExportManifest(strings.NewReader(control))
		require.NoError(t, err)
	}
	changed := func(from, to string) string {
		s := strings.Replace(files(file), from, to, 1)
		require.NotEqual(t, files(file), s)
		return s
	}
	for name, text := range map[string]string{
		"empty":                       "",
		"null":                        "null",
		"text after it":               files(file) + "{}",
		"another format":              changed("werbot-org-export", "tar"),
		"version 2":                   changed(`"version":1`, `"version":2`),
		"no organization":             changed("0190a8e2-7c3b-7def-8123-456789abcd00", uuid.Nil.String()),
		"no schema version":           changed("863", "0"),
		"no time":                     changed(`,"created_at":"2026-12-22T10:00:00Z"`, ""),
		"unknown member":              changed(`"version":1`, `"version":1,"note":""`),
		"member in capitals":          changed(`"version"`, `"Version"`),
		"member twice":                changed(`"complete":true`, `"complete":true,"complete":true`),
		"unknown member of a file":    files(strings.Replace(file, "{", `{"mode":0,`, 1)),
		"unknown member of a skip":    skips(strings.Replace(skip, "{", `{"error":"x",`, 1)),
		"no list of files":            exampleManifest("true", "[]", "null"),
		"no list of skipped":          exampleManifest("true", "null", "[]"),
		"complete with skipped":       exampleManifest("true", "["+skip+"]", "[]"),
		"incomplete without skipped":  exampleManifest("false", "[]", "[]"),
		"nothing about completeness":  changed(`"complete":true,`, ""),
		"skipped twice":               skips(skip, exampleSkip(exampleSession, SkipChunkMissing)),
		"skipped and in the archive":  exampleManifest("false", "["+skip+"]", "["+exampleFile("recordings/"+exampleSession+"/manifest.json")+"]"),
		"skipped without a reason":    skips(exampleSkip(exampleSession, "")),
		"skipped for another reason":  skips(exampleSkip(exampleSession, "bucket acme: AccessDenied")),
		"skipped without a session":   skips(exampleSkip(uuid.Nil.String(), SkipKeyLost)),
		"empty entries of files":      files("{}"),
		"empty entries of skipped":    skips("{}"),
		"path above":                  files(exampleFile("../x")),
		"path above, inside":          files(exampleFile("tables/../../x")),
		"path with a second spelling": files(exampleFile("tables/../x")),
		"absolute path":               files(exampleFile("/abs")),
		"backslash":                   files(exampleFile(`a\b`)),
		"drive":                       files(exampleFile("C:x")),
		"directory":                   files(exampleFile("tables/")),
		"current directory":           files(exampleFile(".")),
		"no path":                     files(exampleFile("")),
		"path twice":                  files(file, file),
		"lists itself":                files(exampleFile("manifest.json")),
		"skipped and a chunk of it":   exampleManifest("false", "["+skip+"]", "["+exampleFile("recordings/"+exampleSession+"/00000000.gz")+"]"),
		"chunk":                       files(exampleFile("recordings/" + exampleSession + "/00000000.gz")),
		"recording in capitals":       files(exampleFile("recordings/" + strings.ToUpper(exampleSession) + "/manifest.json")),
		"recording without a session": files(exampleFile("recordings/x/manifest.json")),
		"line break":                  files(exampleFile("a\nb")),
		"NUL":                         files(strings.Replace(file, "tables", `\u0000`, 1)),
		"no size":                     files(strings.Replace(file, `"bytes":0,`, "", 1)),
		"size null":                   files(strings.Replace(file, `"bytes":0`, `"bytes":null`, 1)),
		"negative size":               files(strings.Replace(file, `"bytes":0`, `"bytes":-1`, 1)),
		"short hash":                  files(strings.Replace(file, exampleSHA, exampleSHA[1:], 1)),
		"hash in capitals":            files(strings.Replace(file, exampleSHA, strings.ToUpper(exampleSHA), 1)),
		"hash not in hex":             files(strings.Replace(file, exampleSHA, "g"+exampleSHA[1:], 1)),
	} {
		t.Run(name, func(t *testing.T) {
			m, err := ReadExportManifest(strings.NewReader(text))
			require.Error(t, err)
			assert.Zero(t, m)
			assert.Less(t, len(err.Error()), 400)
		})
	}
}

// TestReadExportManifestShortErrors: an error does not repeat a long text.
func TestReadExportManifestShortErrors(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 1<<20)
	file := exampleFile("tables/a.ndjson")
	for name, text := range map[string]string{
		"path":           exampleManifest("true", "[]", "["+exampleFile("/"+long)+"]"),
		"path twice":     exampleManifest("true", "[]", "["+exampleFile(long)+","+exampleFile(long)+"]"),
		"size":           exampleManifest("true", "[]", "["+strings.Replace(exampleFile(long), `"bytes":0`, `"bytes":-1`, 1)+"]"),
		"number":         exampleManifest("true", "[]", "["+strings.Replace(file, `"bytes":0`, `"bytes":1`+strings.Repeat("0", 1<<20), 1)+"]"),
		"hash":           exampleManifest("true", "[]", "["+strings.Replace(file, exampleSHA, long, 1)+"]"),
		"reason":         exampleManifest("false", "["+exampleSkip(exampleSession, long)+"]", "[]"),
		"session":        exampleManifest("false", "["+exampleSkip(long, SkipKeyLost)+"]", "[]"),
		"format":         strings.Replace(exampleManifest("true", "[]", "[]"), "werbot-org-export", long, 1),
		"time":           strings.Replace(exampleManifest("true", "[]", "[]"), "2026-12-22T10:00:00Z", long, 1),
		"unknown member": strings.Replace(exampleManifest("true", "[]", "[]"), `"version"`, `"`+long+`"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ReadExportManifest(strings.NewReader(text))
			require.Error(t, err)
			assert.Less(t, len(err.Error()), 1000)
		})
	}
}

// manyFiles is a manifest with n files, as a stream.
func manyFiles(n int) io.Reader {
	text := exampleManifest("true", "[]", "[]")
	return io.MultiReader(strings.NewReader(strings.TrimSuffix(text, "]}")),
		&fileEntries{n: n}, strings.NewReader("]}"))
}

type fileEntries struct {
	i, n      int
	buf, left []byte // left is what of buf, one entry, is not read yet
}

// Read makes an entry without fmt, which costs much with the race detector.
func (f *fileEntries) Read(p []byte) (int, error) {
	if len(f.left) == 0 {
		if f.i == f.n {
			return 0, io.EOF
		}
		f.buf = f.buf[:0]
		if f.i > 0 {
			f.buf = append(f.buf, ',')
		}
		f.buf = strconv.AppendInt(append(f.buf, `{"path":"`...), int64(f.i), 10)
		f.buf = append(f.buf, `","bytes":0,"sha256":"`+exampleSHA+`"}`...)
		f.left = f.buf
		f.i++
	}
	n := copy(p, f.left)
	f.left = f.left[n:]
	return n, nil
}

// TestReadExportManifestSize: 64 MiB are read and one byte more is not. So
// 1 000 001 files are always too many.
func TestReadExportManifestSize(t *testing.T) {
	t.Parallel()
	text := exampleManifest("true", "[]", "[]")
	padded := func(size int) io.Reader {
		return io.MultiReader(strings.NewReader(text), io.LimitReader(spaces{}, int64(size-len(text))))
	}
	_, err := ReadExportManifest(padded(maxManifest))
	require.NoError(t, err)
	_, err = ReadExportManifest(padded(maxManifest + 1))
	require.ErrorIs(t, err, errTooLarge)

	m, err := ReadExportManifest(manyFiles(100_000))
	require.NoError(t, err)
	require.Len(t, m.Files, 100_000)
	_, err = ReadExportManifest(manyFiles(1_000_001))
	require.ErrorIs(t, err, errTooLarge)
}

type spaces struct{}

// Read doubles what it wrote: a loop over 2 × 64 MiB bytes costs seconds with -race.
func (spaces) Read(p []byte) (int, error) {
	if len(p) > 0 {
		p[0] = ' '
	}
	for n := 1; n < len(p); n *= 2 {
		copy(p[n:], p[:n])
	}
	return len(p), nil
}

// TestReadExportManifestStopsEarly: millions of empty entries end at the first
// one, before they take memory.
func TestReadExportManifestStopsEarly(t *testing.T) {
	t.Parallel()
	for _, list := range []string{exampleManifest("true", "[]", "["), exampleManifest("false", "[", "")} {
		text := strings.TrimSuffix(strings.TrimSuffix(list, "}"), `,"files":`)
		src := io.MultiReader(strings.NewReader(text), strings.NewReader(strings.Repeat("{},", maxManifest/4)))
		counted := &countingReader{r: src}
		_, err := ReadExportManifest(counted)
		require.Error(t, err)
		assert.Less(t, counted.n, 1<<20)
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// FuzzExportManifest: what is accepted holds the rules, whatever the text, and
// reads the same after it was written again.
func FuzzExportManifest(f *testing.F) {
	skip := "[" + exampleSkip(exampleSession, SkipStorageRemoved) + "]"
	f.Add(exampleManifest("true", "[]", "["+exampleFile("tables/a.ndjson")+","+exampleFile("README.md")+"]"))
	f.Add(exampleManifest("false", skip, "[]"))
	f.Add(exampleManifest("true", skip, "[]"))
	f.Add(exampleManifest("true", "[]", "["+exampleFile("../x")+"]"))
	f.Add("{}")
	f.Fuzz(func(t *testing.T, text string) {
		m, err := ReadExportManifest(strings.NewReader(text))
		if err != nil {
			return
		}
		checkAccepted(t, m)
		again, err := json.Marshal(&m)
		if err != nil {
			t.Fatal(err)
		}
		m2, err := ReadExportManifest(strings.NewReader(string(again)))
		if err != nil {
			t.Fatalf("%v: %s", err, again)
		}
		if a, b := fmt.Sprint(m), fmt.Sprint(m2); a != b {
			t.Fatalf("%s\n%s", a, b)
		}
	})
}

// checkAccepted checks the rules of a manifest without the code that applies them.
func checkAccepted(t *testing.T, m ExportManifest) {
	t.Helper()
	if m.Complete != (len(m.SkippedRecordings) == 0) {
		t.Fatalf("complete is %t with %d skipped recordings", m.Complete, len(m.SkippedRecordings))
	}
	seen := map[string]bool{"manifest.json": true}
	for _, file := range m.Files {
		if seen[file.Path] || strings.HasPrefix(file.Path, "/") || strings.Contains(file.Path, `\`) || strings.Contains("/"+file.Path+"/", "/../") {
			t.Fatalf("path %q", file.Path)
		}
		seen[file.Path] = true
	}
	for _, s := range m.SkippedRecordings {
		if path := "recordings/" + s.SessionID.String() + "/manifest.json"; seen[path] {
			t.Fatalf("%s is skipped and listed", path)
		}
	}
}
