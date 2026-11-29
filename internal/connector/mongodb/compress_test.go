package mongodb

import (
	"bytes"
	"compress/zlib"
	"runtime"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"
)

func zlibBytes(t testing.TB, p []byte) []byte {
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	if _, err := w.Write(p); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// compressed wraps the body of the message inner (without its header).
func compressed(reqID, original int32, size int, id byte, data []byte) []byte {
	return frame(OpCompressed, reqID, le32(int(original)), le32(size), []byte{id}, data)
}

func TestReadCompressed(t *testing.T) {
	body := doc(t, bson.D{{Key: "find", Value: "u"}, {Key: "$db", Value: "app"}})
	plain := opMsg(42, 0, kind0(body))
	inner := plain[16:]
	for name, data := range map[byte][]byte{compressorNoop: inner, compressorZlib: zlibBytes(t, inner)} {
		m, err := read(compressed(42, OpMsg, len(inner), name, data))
		if err != nil {
			t.Fatalf("compressor %d: %v", name, err)
		}
		if !m.Compressed || m.OpCode != OpMsg || m.RequestID != 42 || !bytes.Equal(m.Body, body) || !bytes.Equal(m.Raw, plain) {
			t.Fatalf("compressor %d: %+v", name, m)
		}
	}
	z := zlibBytes(t, inner)
	rejected(t, "snappy", compressed(1, OpMsg, len(inner), 1, inner))
	rejected(t, "zstd", compressed(1, OpMsg, len(inner), 3, inner))
	rejected(t, "compressor 9", compressed(1, OpMsg, len(inner), 9, inner))
	rejected(t, "nested", compressed(1, OpCompressed, len(inner), compressorNoop, inner))
	rejected(t, "inner OP_QUERY", compressed(1, OpQuery, len(inner), compressorNoop, inner))
	rejected(t, "size above", compressed(1, OpMsg, len(inner)+1, compressorZlib, z))
	rejected(t, "size below", compressed(1, OpMsg, len(inner)-1, compressorZlib, z))
	rejected(t, "noop size", compressed(1, OpMsg, len(inner)-1, compressorNoop, inner))
	rejected(t, "negative size", compressed(1, OpMsg, -1, compressorNoop, inner))
	rejected(t, "zlib trailing", compressed(1, OpMsg, len(inner), compressorZlib, append(bytes.Clone(z), 0)))
	rejected(t, "zlib corrupt", compressed(1, OpMsg, len(inner), compressorZlib, z[:len(z)-1]))
	rejected(t, "header cut", frame(OpCompressed, 1, le32(int(OpMsg)), le32(len(inner))))
	rejected(t, "inner malformed", compressed(1, OpMsg, 4, compressorNoop, []byte{0, 0, 0, 0}))
}

func TestDecompressedDropsChecksum(t *testing.T) {
	body := doc(t, bson.D{{Key: "find", Value: "u"}, {Key: "$db", Value: "app"}})
	inner := opMsg(5, ChecksumPresent|MoreToCome, kind0(body), []byte{9, 9, 9, 9})[16:]
	m, err := read(compressed(5, OpMsg, len(inner), compressorZlib, zlibBytes(t, inner)))
	if err != nil {
		t.Fatal(err)
	}
	want := opMsg(5, MoreToCome, kind0(body))
	if !bytes.Equal(m.Raw, want) || m.Flags != MoreToCome || int(m.Length) != len(want) {
		t.Fatalf("raw %x, want %x (flags %b)", m.Raw, want, m.Flags)
	}
}

// heapGrowth is the heap bytes run allocates.
func heapGrowth(run func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	run()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestZlibBomb(t *testing.T) {
	bomb := zlibBytes(t, make([]byte, MaxMessage+1<<20))
	// The declared size bounds the inflation, not the compressed stream; the
	// buffer grows at most twofold per read (plus append rounding).
	for _, size := range []int{1 << 10, MaxMessage - 16} {
		b := compressed(1, OpMsg, size, compressorZlib, bomb)
		grew := heapGrowth(func() { rejected(t, "bomb", b) })
		if limit := uint64(2*size + 1<<20); grew > limit { //nolint:gosec // size > 0
			t.Errorf("size %d: allocated %d bytes, limit %d", size, grew, limit)
		}
	}
	// A rebuilt OP_MSG must fit MaxMessage too: a valid inner message of
	// MaxMessage bytes is refused before it is inflated.
	big := bsoncore.BuildDocument(nil, bsoncore.AppendBinaryElement(nil, "b", 0, make([]byte, MaxMessage-18)))
	inner := append(le32(0), kind0(big)...)
	rejected(t, "size MaxMessage", compressed(1, OpMsg, len(inner), compressorZlib, zlibBytes(t, inner)))
}
