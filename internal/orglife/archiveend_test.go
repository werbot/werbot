package orglife

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// wholeRecording adds the recording sessionID with one chunk.
func wholeRecording(a *archive, sessionID uuid.UUID) error {
	return a.addRecording(sessionID, recordingManifest(sessionID, "zero"), chunksOf(nil, "zero"))
}

// TestArchiveStops: after an error that is not one of a recording the archive
// takes nothing more, and what was stored does not open as an export.
func TestArchiveStops(t *testing.T) {
	t.Parallel()
	gone := errors.New("database is gone")
	never := func(io.Writer) error { return errors.New("written") }
	addOne := func(add func(int, []byte) error) error { return add(1, []byte("x")) }
	with := func(manifest []byte, gz ...string) func(*archive) error {
		return func(a *archive) error { return a.addRecording(sessionOfA, manifest, chunksOf(nil, gz...)) }
	}
	misfit := "manifest of recording " + exampleSession
	for name, c := range map[string]struct {
		do   func(*archive) error
		want string
	}{
		"write fails": {func(a *archive) error {
			return a.add("tables/b.ndjson", func(w io.Writer) error { return errors.Join(content("half")(w), gone) })
		}, gone.Error()},
		"wrong path":                      {func(a *archive) error { return a.add("../b", never) }, "is not allowed"},
		"repeated path":                   {func(a *archive) error { return a.add("tables/a.ndjson", never) }, "more than once"},
		"path of close":                   {func(a *archive) error { return a.add("README.md", never) }, "must not be listed"},
		"recording outside of its method": {func(a *archive) error { return a.add("recordings/"+exampleSession+"/manifest.json", never) }, "is not added as a recording"},
		"recording twice": {func(a *archive) error {
			return errors.Join(wholeRecording(a, sessionOfA), a.addRecording(sessionOfA, nil, func(func(int, []byte) error) error { return errors.New("read") }))
		}, "more than once"},
		"chunk out of order": {func(a *archive) error { return a.addRecording(sessionOfA, nil, addOne) }, "chunk 1 of recording " + exampleSession + " after 0 chunks"},
		"chunk out of order, error dropped": {func(a *archive) error {
			return a.addRecording(sessionOfA, nil, func(add func(int, []byte) error) error { _ = addOne(add); return nil })
		}, "after 0 chunks"},
		"no recording manifest":              {with(nil, "zero"), misfit},
		"an empty recording manifest":        {with([]byte("{}"), "zero"), misfit},
		"the manifest of another recording":  {with(recordingManifest(exportOfA, "zero"), "zero"), misfit},
		"fewer chunks than the manifest has": {with(recordingManifest(sessionOfA, "zero", ""), "zero"), misfit},
		"other bytes than the manifest has":  {with(recordingManifest(sessionOfA, "zer"), "zero"), misfit},
		"a recording without a session": {func(a *archive) error {
			return a.addRecording(uuid.Nil, []byte(`{"manifest":{"chunks":1,"bytes":4}}`), chunksOf(nil, "zero"))
		}, "does not fit its 1 chunks"},
		"a recording without chunks": {with(recordingManifest(sessionOfA)), misfit},
		"no temporary directory": {func(a *archive) error {
			a.tmpDir += "/none"
			return wholeRecording(a, sessionOfA)
		}, "no such file"},
		"too many files": {func(a *archive) error {
			a.room = 100
			return a.add("tables/b.ndjson", content("x"))
		}, errTooLarge.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			ar, stored := testArchive(t, t.TempDir())
			require.NoError(t, ar.add("tables/a.ndjson", content("a")))
			err := c.do(ar)
			require.ErrorContains(t, err, c.want)
			require.ErrorIs(t, err, ar.err)
			notEnded(t, ar, stored)
		})
	}
}

// notEnded wants that ar is of no use any more and that stored, with all that ar
// still holds back, does not open to its end.
func notEnded(t *testing.T, ar *archive, stored *bytes.Buffer) {
	t.Helper()
	failure := ar.err
	require.Error(t, failure)
	require.Equal(t, failure, ar.add("tables/c.ndjson", content("c")))
	require.Equal(t, failure, wholeRecording(ar, uuid.New()))
	require.Equal(t, failure, ar.close(exportHead(), 0))
	require.NoError(t, errors.Join(ar.tar.Flush(), ar.gz.Flush()))
	require.NoError(t, ar.stream.(*sealWriter).flush(false))
	plain, err := io.ReadAll(opened(t, stored))
	require.ErrorIs(t, err, errTruncated)
	assert.NotContains(t, string(plain), "half")
}

// TestArchiveStorageFails: an error of the storage reaches the caller at the
// latest from close, whichever write it is.
func TestArchiveStorageFails(t *testing.T) {
	t.Parallel()
	gone := errors.New("storage is gone")
	big := string(noise(1, segmentSize))
	for n := 1; ; n++ {
		dst := &failingWriter{n: n, err: gone}
		ar := newArchive(dst, exportAEAD(t, 1), exportOfA, t.TempDir())
		_ = ar.add("tables/a.ndjson", content(big))
		err := ar.close(exportHead(), 0)
		if err == nil {
			assert.Equal(t, 3, n, "two segments, so two writes")
			unpacked(t, opened(t, &dst.Buffer))
			return
		}
		require.ErrorIs(t, err, gone)
		_, err = io.ReadAll(opened(t, &dst.Buffer))
		require.ErrorIs(t, err, errTruncated)
	}
}

// TestArchiveCloseChecks: close ends no export that contradicts itself or that
// says less than the archive knows.
func TestArchiveCloseChecks(t *testing.T) {
	t.Parallel()
	damaged := errors.New("damaged")
	failed := func(a *archive, err error) {
		require.ErrorIs(t, a.addRecording(sessionOfA, nil, chunksOf(err, "zero")), err)
	}
	skip := SkippedRecording{sessionOfA, SkipKeyLost}
	for name, c := range map[string]struct {
		do   func(*archive)
		head ExportManifest
		want string // "" when close ends the export
	}{
		"nothing wrong":              {func(*archive) {}, exportHead(), ""},
		"no organization":            {func(*archive) {}, ExportManifest{SchemaVersion: 1, CreatedAt: time.Now()}, "org_id"},
		"another reason":             {func(*archive) {}, exportHead(SkippedRecording{sessionOfA, "gone"}), "unknown reason"},
		"skipped twice":              {func(*archive) {}, exportHead(skip, skip), "more than once"},
		"skipped and added":          {func(a *archive) { require.NoError(t, wholeRecording(a, sessionOfA)) }, exportHead(skip), "more than once"},
		"failed and listed":          {func(a *archive) { failed(a, damaged) }, exportHead(skip), ""},
		"failed, not listed":         {func(a *archive) { failed(a, damaged) }, exportHead(), "is not listed as skipped"},
		"failed, another one listed": {func(a *archive) { failed(a, damaged) }, exportHead(SkippedRecording{exportOfA, SkipKeyLost}), "is not listed as skipped"},
		"failed, then added":         {func(a *archive) { failed(a, damaged); require.NoError(t, wholeRecording(a, sessionOfA)) }, exportHead(), ""},
		"deleted":                    {func(a *archive) { failed(a, errRecordingDeleted) }, exportHead(), ""},
		"failed and deleted":         {func(a *archive) { failed(a, errors.Join(damaged, errRecordingDeleted)) }, exportHead(), "is not listed as skipped"},
		"failed, then deleted":       {func(a *archive) { failed(a, damaged); failed(a, errRecordingDeleted) }, exportHead(), ""},
	} {
		t.Run(name, func(t *testing.T) {
			ar, stored := testArchive(t, t.TempDir())
			c.do(ar)
			err := ar.close(c.head, 0)
			if c.want != "" {
				require.ErrorContains(t, err, c.want)
				notEnded(t, ar, stored)
				return
			}
			require.NoError(t, err)
			_, files := unpacked(t, opened(t, stored))
			assert.Equal(t, c.head.SkippedRecordings, nilIfEmpty(verifiedManifest(t, files).SkippedRecordings))
		})
	}
}

func nilIfEmpty(s []SkippedRecording) []SkippedRecording {
	if len(s) == 0 {
		return nil
	}
	return s
}

// TestArchiveTooManySkipped: a list of skipped recordings that makes
// manifest.json larger than its reader takes ends no export.
func TestArchiveTooManySkipped(t *testing.T) {
	t.Parallel()
	skipped := make([]SkippedRecording, maxManifest/80)
	for i := range skipped {
		binary.BigEndian.PutUint64(skipped[i].SessionID[8:], uint64(i+1))
		skipped[i].Reason = SkipStorageRemoved
	}
	ar, stored := testArchive(t, t.TempDir())
	require.ErrorIs(t, ar.close(exportHead(skipped...), 0), errTooLarge)
	notEnded(t, ar, stored)
}
