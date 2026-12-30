package orglife

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"

	"github.com/google/uuid"
)

// errRecordingDeleted is what the chunks of addRecording return, not wrapped, for a
// recording that retention deleted meanwhile. It is neither in the archive nor skipped.
var errRecordingDeleted = errors.New("orglife: recording was deleted")

// addRecording adds a finished recording: manifest, the object that
// session.Recordings.ManifestBody returns, and the chunks that chunks gives to
// add in order. Only the manifest is listed; it covers the chunks, so one of
// another session or with another number or size of chunks ends the archive.
//
// Nothing is in the archive before chunks returned nil. Its error is returned as
// it is and does not end the archive, but close then wants the recording among
// the skipped ones, unless the error is errRecordingDeleted or a later call added
// it. An error of the archive itself ends it, as in add; close returns it too.
func (a *archive) addRecording(sessionID uuid.UUID, manifest []byte, chunks func(add func(seq int, gz []byte) error) error) error {
	path := recordingPath(sessionID, manifestName)
	if a.err == nil {
		a.err = a.take(path)
	}
	if a.err != nil {
		return a.err
	}
	tmp, err := a.temp(a.tmpDir)
	if err != nil {
		a.err = err
		return a.err
	}
	defer func() { _ = tmp.Close() }()
	sizes, err := a.spool(sessionID, tmp, chunks)
	if a.err != nil {
		return a.err
	}
	delete(a.failed, sessionID)
	if err != nil {
		delete(a.paths, path)
		if err != errRecordingDeleted { //nolint:errorlint // joined with another failure it lets no recording go
			a.failed[sessionID] = struct{}{}
		}
		return err
	}
	if a.err = checkRecording(sessionID, manifest, sizes); a.err == nil {
		a.err = a.storeRecording(path, sessionID, manifest, tmp, sizes)
	}
	return a.err
}

// spool writes what chunks gives to tmp and returns the sizes. The error is that
// of chunks; one of its own is in a.err.
func (a *archive) spool(sessionID uuid.UUID, tmp io.Writer, chunks func(add func(seq int, gz []byte) error) error) (sizes []int64, err error) {
	err = chunks(func(seq int, gz []byte) error {
		if a.err != nil {
			return a.err
		}
		if seq != len(sizes) {
			a.err = fmt.Errorf("orglife: archive: chunk %d of recording %s after %d chunks", seq, sessionID, len(sizes))
		} else if _, err := tmp.Write(gz); err != nil {
			a.err = fmt.Errorf("orglife: archive: %w", err)
		}
		sizes = append(sizes, int64(len(gz)))
		a.progress.add(0, len(gz), 0, 1)
		return a.err
	})
	return sizes, err
}

// checkRecording compares what the manifest of a recording says with its chunks.
// Their hash chain and the signature are the business of session.Recordings.
func checkRecording(sessionID uuid.UUID, manifest []byte, sizes []int64) error {
	var object struct {
		Manifest struct {
			SessionID uuid.UUID `json:"session_id"`
			Chunks    int       `json:"chunks"`
			Bytes     int64     `json:"bytes"`
		} `json:"manifest"`
	}
	if err := json.Unmarshal(manifest, &object); err != nil {
		return fmt.Errorf("orglife: archive: manifest of recording %s: %w", sessionID, err)
	}
	var total int64
	for _, size := range sizes {
		total += size
	}
	if m := object.Manifest; len(sizes) == 0 || sessionID == uuid.Nil || m.SessionID != sessionID || m.Chunks != len(sizes) || m.Bytes != total {
		return fmt.Errorf("orglife: archive: manifest of recording %s does not fit its %d chunks", sessionID, len(sizes))
	}
	return nil
}

func (a *archive) storeRecording(path string, sessionID uuid.UUID, manifest []byte, chunks io.ReadSeeker, sizes []int64) error {
	err := a.addListed(path, func(w io.Writer) error {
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
