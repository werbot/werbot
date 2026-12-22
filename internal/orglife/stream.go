package orglife

import (
	"bufio"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/google/uuid"
)

// An export is stored as segments of nonce(12) || sealed. Each holds
// segmentSize bytes of the archive, only the last one can hold less.
const (
	segmentSize     = 1 << 20
	segmentTag      = 16
	segmentOverhead = 12 + segmentTag
)

var (
	errTruncated = errors.New("orglife: truncated export")
	errDamaged   = errors.New("orglife: damaged or truncated export")
	errClosed    = errors.New("orglife: write to a closed export")
)

// segmentAAD binds a segment to its export, its place, the end of the export and
// the segment before it, whose tag is prev (zeros for the first). A job that
// starts again seals with the same export and key: prev keeps the segments of
// its attempts apart.
func segmentAAD(exportID uuid.UUID, seq uint64, last bool, prev [segmentTag]byte) []byte {
	aad := binary.BigEndian.AppendUint64(exportID[:], seq)
	if last {
		aad = append(aad, 1)
	} else {
		aad = append(aad, 0)
	}
	return append(aad, prev[:]...)
}

// tagOf is the tag at the end of a sealed segment.
func tagOf(sealed []byte) [segmentTag]byte {
	return [segmentTag]byte(sealed[len(sealed)-segmentTag:])
}

// sealStream returns a writer that seals what it gets with a, an AEAD of orgkey
// for exportID, and writes it to dst. Close seals the last segment, which tells a
// reader that the export is whole: archive.close alone calls it, as its last step.
// It does not close dst. After an error every call fails, Close too.
//
// The AEAD makes a random nonce for each segment. That is safe here, and a
// counter would not be: an attempt that starts again has the same export id, so
// the same key, and would repeat the nonces of the attempt before it for other
// data. The key of one export id is good for 2^32 segments, 4 PiB; a bucket takes
// at most 320,000 (10,000 parts of 32 MiB) for one attempt.
func sealStream(dst io.Writer, a cipher.AEAD, exportID uuid.UUID) io.WriteCloser {
	return &sealWriter{dst: dst, aead: a, exportID: exportID,
		plain: make([]byte, 0, segmentSize), sealed: make([]byte, 0, segmentSize+segmentOverhead)}
}

type sealWriter struct {
	dst           io.Writer
	aead          cipher.AEAD
	exportID      uuid.UUID
	seq           uint64
	prev          [segmentTag]byte
	plain, sealed []byte
	err           error
}

func (w *sealWriter) Write(p []byte) (n int, err error) {
	for n < len(p) && w.err == nil {
		if len(w.plain) == segmentSize {
			w.err = w.flush(false)
			continue
		}
		m := min(len(p)-n, segmentSize-len(w.plain))
		w.plain = append(w.plain, p[n:n+m]...)
		n += m
	}
	return n, w.err
}

func (w *sealWriter) Close() error {
	if w.err != nil {
		return w.err
	}
	if w.err = w.flush(true); w.err != nil {
		return w.err
	}
	w.err = errClosed
	return nil
}

func (w *sealWriter) flush(last bool) error {
	aad := segmentAAD(w.exportID, w.seq, last, w.prev)
	sealed := w.aead.Seal(w.sealed, nil, w.plain, aad) //nolint:gosec // G407: the AEAD of orgkey makes a random nonce itself
	w.seq, w.prev, w.plain = w.seq+1, tagOf(sealed), w.plain[:0]
	_, err := w.dst.Write(sealed)
	return err
}

// openStream returns a reader of what sealStream wrote to src. It gives only the
// content of segments that opened. An export that was cut, changed, put together
// from others or continued after its end is an error, never io.EOF, so what was
// read before io.EOF is not yet the export.
func openStream(src io.Reader, a cipher.AEAD, exportID uuid.UUID) io.Reader {
	return &openReader{src: bufio.NewReaderSize(src, segmentSize+segmentOverhead+1), aead: a, exportID: exportID,
		buf: make([]byte, 0, segmentSize)}
}

type openReader struct {
	src      *bufio.Reader
	aead     cipher.AEAD
	exportID uuid.UUID
	seq      uint64
	prev     [segmentTag]byte
	buf      []byte
	plain    []byte // opened and not read yet, in buf
	err      error
}

func (r *openReader) Read(p []byte) (int, error) {
	for len(r.plain) == 0 && r.err == nil {
		r.err = r.next()
	}
	if len(r.plain) == 0 {
		return 0, r.err
	}
	n := copy(p, r.plain)
	r.plain = r.plain[n:]
	return n, nil
}

// next opens the next segment and is io.EOF after the last one. The byte behind a
// segment shows whether it is the last.
func (r *openReader) next() error {
	sealed, err := r.src.Peek(segmentSize + segmentOverhead + 1)
	last := err == io.EOF //nolint:errorlint // a wrapped EOF is a failure of the source
	switch {
	case !last && err != nil:
		return fmt.Errorf("orglife: read export: %w", err)
	case !last:
		sealed = sealed[:segmentSize+segmentOverhead]
	case len(sealed) == 0:
		return errTruncated
	}
	if r.plain, err = r.open(sealed, last); err != nil {
		if _, notLast := r.open(sealed, false); last && notLast == nil {
			return errTruncated
		}
		return fmt.Errorf("%w: segment %d", errDamaged, r.seq)
	}
	r.seq, r.prev = r.seq+1, tagOf(sealed)
	if last {
		return io.EOF
	}
	_, err = r.src.Discard(len(sealed))
	return err
}

func (r *openReader) open(sealed []byte, last bool) ([]byte, error) {
	return r.aead.Open(r.buf, nil, sealed, segmentAAD(r.exportID, r.seq, last, r.prev))
}
