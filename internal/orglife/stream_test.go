package orglife

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"testing"
	"testing/iotest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var exportOfA = uuid.MustParse("0190a8e2-8d4c-7aaa-9bcd-ef0123456789")

// exportAEAD is an AEAD as orgkey makes it, with a key of 32 bytes key.
func exportAEAD(t testing.TB, key byte) cipher.AEAD {
	t.Helper()
	block, err := aes.NewCipher(installKey(key))
	require.NoError(t, err)
	a, err := cipher.NewGCMWithRandomNonce(block)
	require.NoError(t, err)
	return a
}

// noise is n bytes that differ from place to place and from seed to seed.
func noise(seed byte, n int) []byte {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{seed}).Read(b)
	return b
}

func sealExport(t testing.TB, a cipher.AEAD, id uuid.UUID, plain []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w := sealStream(&out, a, id)
	_, err := io.Copy(w, iotest.HalfReader(bytes.NewReader(plain)))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return out.Bytes()
}

// segments cuts a sealed export into its segments.
func segments(sealed []byte) [][]byte {
	return slices.Collect(slices.Chunk(sealed, segmentSize+segmentOverhead))
}

func joined(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

// TestExportStream: what was sealed opens, whatever its size, and has the
// documented format.
func TestExportStream(t *testing.T) {
	t.Parallel()
	a := exportAEAD(t, 1)
	for _, size := range []int{0, 1, segmentSize - 1, segmentSize, segmentSize + 1, 2*segmentSize + segmentSize/2, 3 * segmentSize} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			plain := noise(1, size)
			sealed := sealExport(t, a, exportOfA, plain)
			got, err := io.ReadAll(openStream(iotest.HalfReader(bytes.NewReader(sealed)), a, exportOfA))
			require.NoError(t, err)
			assert.True(t, bytes.Equal(plain, got))
			assert.Len(t, segments(sealed), max(1, (size+segmentSize-1)/segmentSize))
		})
	}
}

// TestExportStreamFormat opens the segments without openStream: nonce(12) ||
// sealed, with export id, number, last byte and the tag before as AAD.
func TestExportStreamFormat(t *testing.T) {
	t.Parallel()
	plain := noise(1, 2*segmentSize+5)
	block, err := aes.NewCipher(installKey(1))
	require.NoError(t, err)
	gcm, err := cipher.NewGCM(block)
	require.NoError(t, err)
	var got []byte
	prev, nonces := make([]byte, 16), map[string]bool{}
	for seq, s := range segments(sealExport(t, exportAEAD(t, 1), exportOfA, plain)) {
		aad := binary.BigEndian.AppendUint64(slices.Clone(exportOfA[:]), uint64(seq))
		aad = append(aad, []byte{0, 0, 1}[seq])
		opened, err := gcm.Open(nil, s[:12], s[12:], append(aad, prev...))
		require.NoError(t, err, seq)
		got, prev, nonces[string(s[:12])] = append(got, opened...), s[len(s)-16:], true
	}
	assert.True(t, bytes.Equal(plain, got))
	assert.Len(t, nonces, 3)
}

// refused opens sealed, wants an error that is want and exactly the content of
// the first good segments of plain before it, and the same error again after it.
func refused(t *testing.T, a cipher.AEAD, sealed, plain []byte, good int, want error) {
	t.Helper()
	r := openStream(bytes.NewReader(sealed), a, exportOfA)
	got, err := io.ReadAll(r)
	require.ErrorIs(t, err, want)
	assert.True(t, bytes.Equal(plain[:min(good*segmentSize, len(plain))], got), "released %d bytes", len(got))
	n, again := r.Read(make([]byte, 1))
	assert.Zero(t, n)
	assert.Equal(t, err, again)
}

// TestExportStreamRefuses: an export that is not whole and as it was written ends
// with an error, after the segments before the wrong place and no byte of it.
func TestExportStreamRefuses(t *testing.T) {
	t.Parallel()
	a := exportAEAD(t, 1)
	plain := noise(1, 3*segmentSize+segmentSize/2)
	sealed := sealExport(t, a, exportOfA, plain)
	s := segments(sealed)
	require.Len(t, s, 4)
	got, err := io.ReadAll(openStream(bytes.NewReader(joined(s...)), a, exportOfA))
	require.NoError(t, err, "control")
	require.True(t, bytes.Equal(plain, got))

	flipped := func(at int) []byte {
		b := bytes.Clone(sealed)
		b[at] ^= 1
		return b
	}
	const full = segmentSize + segmentOverhead
	for name, c := range map[string]struct {
		sealed []byte
		good   int
		want   error
	}{
		"empty":                       {nil, 0, errTruncated},
		"cut after the first":         {joined(s[:1]...), 0, errTruncated},
		"without the last":            {joined(s[:3]...), 2, errTruncated},
		"cut in a segment":            {sealed[:full+100], 1, errDamaged},
		"cut in the last":             {sealed[:len(sealed)-1], 3, errDamaged},
		"cut in a nonce":              {sealed[:full+5], 1, errDamaged},
		"one byte into the next":      {sealed[:full+1], 1, errDamaged},
		"swapped":                     {joined(s[0], s[2], s[1], s[3]), 1, errDamaged},
		"repeated":                    {joined(s[0], s[1], s[1], s[2], s[3]), 2, errDamaged},
		"first repeated":              {joined(s[0], s[0], s[1], s[2], s[3]), 1, errDamaged},
		"one missing":                 {joined(s[0], s[2], s[3]), 1, errDamaged},
		"first missing":               {joined(s[1], s[2], s[3]), 0, errDamaged},
		"only the last":               {s[3], 0, errDamaged},
		"last repeated":               {joined(sealed, s[3]), 3, errDamaged},
		"a byte after the last":       {joined(sealed, []byte{0}), 3, errDamaged},
		"another export after it":     {joined(sealed, sealed), 3, errDamaged},
		"changed in a nonce":          {flipped(full), 1, errDamaged},
		"changed in a segment":        {flipped(full + 500), 1, errDamaged},
		"changed in a tag":            {flipped(2*full - 1), 1, errDamaged},
		"changed in the last segment": {flipped(len(sealed) - 1), 3, errDamaged},
	} {
		t.Run(name, func(t *testing.T) { refused(t, a, c.sealed, plain, c.good, c.want) })
	}
}

// TestExportStreamForeign: a segment of another export, of another organization or
// of another attempt at the same export does not open, at any place.
func TestExportStreamForeign(t *testing.T) {
	t.Parallel()
	a := exportAEAD(t, 1)
	const size = 3*segmentSize + 7
	plain := noise(1, size)
	ours := segments(sealExport(t, a, exportOfA, plain))
	other := uuid.MustParse("0190a8e2-8d4c-7aaa-9bcd-ef012345678a")
	for name, theirs := range map[string][][]byte{
		"another export":                    segments(sealExport(t, a, other, plain)),
		"another organization":              segments(sealExport(t, exportAEAD(t, 2), exportOfA, plain)),
		"another attempt":                   segments(sealExport(t, a, exportOfA, noise(2, size))),
		"another attempt, the same content": segments(sealExport(t, a, exportOfA, plain)),
	} {
		t.Run(name, func(t *testing.T) {
			require.Len(t, theirs, len(ours))
			for joint := 1; joint < len(ours); joint++ {
				refused(t, a, joined(joined(ours[:joint]...), joined(theirs[joint:]...)), plain, joint, errDamaged)
			}
		})
	}
	refused(t, a, sealExport(t, a, other, plain), plain, 0, errDamaged)
	refused(t, exportAEAD(t, 2), joined(ours...), plain, 0, errDamaged)
}

// failingWriter fails from its nth Write on.
type failingWriter struct {
	bytes.Buffer
	n   int
	err error
}

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.n--; w.n <= 0 {
		return 0, w.err
	}
	return w.Buffer.Write(p)
}

// TestExportStreamWriteError: after a failed write the export cannot be ended, so
// what was stored never opens as a whole one.
func TestExportStreamWriteError(t *testing.T) {
	t.Parallel()
	a := exportAEAD(t, 1)
	gone := errors.New("storage is gone")
	dst := &failingWriter{n: 2, err: gone}
	w := sealStream(dst, a, exportOfA)
	n, err := w.Write(noise(1, 3*segmentSize))
	require.ErrorIs(t, err, gone)
	assert.Less(t, n, 3*segmentSize)
	dst.n = 100 // the storage is back
	_, err = w.Write([]byte("x"))
	require.ErrorIs(t, err, gone)
	require.ErrorIs(t, w.Close(), gone)
	_, err = io.ReadAll(openStream(&dst.Buffer, a, exportOfA))
	require.ErrorIs(t, err, errTruncated)
}

// TestExportStreamClosed: nothing follows the last segment.
func TestExportStreamClosed(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	w := sealStream(&out, exportAEAD(t, 1), exportOfA)
	require.NoError(t, w.Close())
	size := out.Len()
	_, err := w.Write([]byte("x"))
	require.ErrorIs(t, err, errClosed)
	require.ErrorIs(t, w.Close(), errClosed)
	assert.Equal(t, size, out.Len())
}

// TestExportStreamReadError: a storage that fails is not the end of an export.
func TestExportStreamReadError(t *testing.T) {
	t.Parallel()
	a := exportAEAD(t, 1)
	plain := noise(1, segmentSize+10)
	sealed := sealExport(t, a, exportOfA, plain)
	for _, gone := range []error{errors.New("storage is gone"), io.ErrUnexpectedEOF, fmt.Errorf("storage: %w", io.EOF)} {
		src := io.MultiReader(bytes.NewReader(sealed), iotest.ErrReader(gone))
		got, err := io.ReadAll(openStream(src, a, exportOfA))
		require.ErrorIs(t, err, gone)
		assert.True(t, bytes.Equal(plain[:segmentSize], got))
	}

	r := openStream(iotest.TimeoutReader(bytes.NewReader(sealed)), a, exportOfA) // fails once
	for range 2 {
		_, err := io.ReadAll(r)
		require.ErrorIs(t, err, iotest.ErrTimeout, "a reader that failed does not go on")
	}
}
