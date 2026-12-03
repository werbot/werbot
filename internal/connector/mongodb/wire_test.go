package mongodb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"
)

func le32(v int) []byte { return binary.LittleEndian.AppendUint32(nil, uint32(v)) } //nolint:gosec // test frames

// frame is a message of opcode op whose body is the concatenated parts.
func frame(op, reqID int32, parts ...[]byte) []byte {
	b := make([]byte, 16)
	for _, p := range parts {
		b = append(b, p...)
	}
	binary.LittleEndian.PutUint32(b[0:], uint32(len(b))) //nolint:gosec // test frames
	binary.LittleEndian.PutUint32(b[4:], uint32(reqID))  //nolint:gosec // test frames
	binary.LittleEndian.PutUint32(b[12:], uint32(op))    //nolint:gosec // test frames
	return b
}

func opMsg(reqID int32, flags uint32, sections ...[]byte) []byte {
	return frame(OpMsg, reqID, append([][]byte{binary.LittleEndian.AppendUint32(nil, flags)}, sections...)...)
}

func kind0(d []byte) []byte { return append([]byte{0}, d...) }

func kind1(id string, docs ...[]byte) []byte {
	b := append([]byte(id), 0)
	for _, d := range docs {
		b = append(b, d...)
	}
	return append(append([]byte{1}, le32(4+len(b))...), b...)
}

func doc(t testing.TB, d bson.D) []byte {
	t.Helper()
	b, err := bson.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func read(b []byte) (Message, error) { return ReadMessage(bytes.NewReader(b)) }

func rejected(t *testing.T, name string, b []byte) {
	t.Helper()
	if _, err := read(b); !errors.Is(err, ErrRejected) {
		t.Errorf("%s: err %v, want ErrRejected", name, err)
	}
}

func TestReadOpMsg(t *testing.T) {
	body := doc(t, bson.D{{Key: "find", Value: "u"}, {Key: "$db", Value: "app"}})
	d1, d2 := doc(t, bson.D{{Key: "a", Value: 1}}), doc(t, bson.D{{Key: "b", Value: 2}})
	b := opMsg(7, 0, kind0(body), kind1("documents", d1, d2))
	m, err := read(b)
	if err != nil {
		t.Fatal(err)
	}
	if m.Header != (Header{Length: int32(len(b)), RequestID: 7, OpCode: OpMsg}) || !bytes.Equal(m.Raw, b) || m.Compressed { //nolint:gosec // test frame
		t.Fatalf("header %+v", m.Header)
	}
	if !bytes.Equal(m.Body, body) || len(m.Seqs) != 1 || m.Seqs[0].ID != "documents" || len(m.Seqs[0].Docs) != 2 {
		t.Fatalf("sections %v %v", m.Body, m.Seqs)
	}
	if !bytes.Equal(m.Seqs[0].Docs[1], d2) {
		t.Fatalf("sequence %v", m.Seqs[0].Docs)
	}
}

func TestReadOpMsgFlags(t *testing.T) {
	body := doc(t, bson.D{{Key: "find", Value: "u"}, {Key: "$db", Value: "app"}})
	// checksumPresent: the last 4 bytes are not a section; Raw stays as received.
	b := opMsg(8, ChecksumPresent|MoreToCome, kind0(body), []byte{1, 2, 3, 4})
	m, err := read(b)
	if err != nil || !bytes.Equal(m.Body, body) || len(m.Seqs) != 0 || !bytes.Equal(m.Raw, b) {
		t.Fatalf("checksum: %v %+v", err, m)
	}
	if m.Flags != ChecksumPresent|MoreToCome {
		t.Fatalf("flags %b", m.Flags)
	}
	// exhaustAllowed and optional bits 17–31 pass.
	if _, err = read(opMsg(9, ExhaustAllowed|1<<20, kind0(body))); err != nil {
		t.Fatal(err)
	}
}

// failReader fails the test when more than the 16-byte header is read.
type failReader struct {
	t *testing.T
	r io.Reader
	n int
}

func (f *failReader) Read(p []byte) (int, error) {
	if f.n >= 16 {
		f.t.Fatal("body read after a rejected header")
	}
	n, err := f.r.Read(p[:min(len(p), 16-f.n)])
	f.n += n
	return n, err
}

func TestReadOpMsgMalformed(t *testing.T) {
	body := doc(t, bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "admin"}})
	short := opMsg(1, 0, kind0(body))
	binary.LittleEndian.PutUint32(short, 15)
	huge := opMsg(1, 0, kind0(body))
	binary.LittleEndian.PutUint32(huge, MaxMessage+1)
	for name, b := range map[string][]byte{"length 15": short, "length MaxMessage+1": huge} {
		if _, err := ReadMessage(&failReader{t: t, r: bytes.NewReader(b)}); !errors.Is(err, ErrRejected) {
			t.Errorf("%s: err %v", name, err)
		}
	}
	broken := bytes.Clone(body)
	broken[len(broken)-1] = 1
	beyond := kind1("documents", body)
	binary.LittleEndian.PutUint32(beyond[1:], uint32(len(beyond)+10)) //nolint:gosec // test frame
	for name, b := range map[string][]byte{
		"two kind-0":          opMsg(1, 0, kind0(body), kind0(body)),
		"no kind-0":           opMsg(1, 0, kind1("documents", body)),
		"section past end":    opMsg(1, 0, kind0(body), beyond),
		"doc past end":        opMsg(1, 0, kind0(body[:len(body)-1])),
		"broken bson":         opMsg(1, 0, kind0(broken)),
		"flag bit 3":          opMsg(1, 1<<3, kind0(body)),
		"flag bit 15":         opMsg(1, 1<<15, kind0(body)),
		"section kind 2":      opMsg(1, 0, kind0(body), []byte{2, 5, 0, 0, 0}),
		"checksum too short":  opMsg(1, ChecksumPresent, []byte{0, 0}),
		"flags cut":           frame(OpMsg, 1, []byte{0, 0}),
		"kind-1 no id end":    opMsg(1, 0, kind0(body), []byte{1, 6, 0, 0, 0, 'a', 'b'}),
		"kind-1 size under 5": opMsg(1, 0, kind0(body), []byte{1, 3, 0, 0, 0}),
	} {
		rejected(t, name, b)
	}
}

// nested is a document n levels deep (the outer one counts); every second
// level is an array when arrays is set.
func nested(n int, arrays bool) []byte {
	d := bsoncore.BuildDocument(nil)
	for i := 1; i < n; i++ {
		if arrays && i%2 == 1 {
			d = bsoncore.BuildDocument(nil, bsoncore.AppendArrayElement(nil, "a", d))
		} else {
			d = bsoncore.BuildDocument(nil, bsoncore.AppendDocumentElement(nil, "a", d))
		}
	}
	return d
}

func TestReadMessageDepthLimit(t *testing.T) {
	ok := doc(t, bson.D{{Key: "insert", Value: "u"}})
	for _, arrays := range []bool{false, true} {
		if _, err := read(opMsg(1, 0, kind0(nested(maxDepth, arrays)))); err != nil {
			t.Fatalf("depth %d arrays %v: %v", maxDepth, arrays, err)
		}
		if _, err := read(opMsg(1, 0, kind0(ok), kind1("documents", nested(maxDepth, arrays)))); err != nil {
			t.Fatalf("kind-1 depth %d arrays %v: %v", maxDepth, arrays, err)
		}
		rejected(t, "body 201", opMsg(1, 0, kind0(nested(maxDepth+1, arrays))))
		rejected(t, "kind-1 201", opMsg(1, 0, kind0(ok), kind1("documents", ok, nested(maxDepth+1, arrays))))
	}
	// Code with scope: the scope document is one level deeper.
	scope := bsoncore.AppendCodeWithScopeElement(nil, "c", "x", nested(maxDepth, false))
	rejected(t, "scope 201", opMsg(1, 0, kind0(bsoncore.BuildDocument(nil, scope))))
}

func TestReadMessageTrailingBytes(t *testing.T) {
	body := doc(t, bson.D{{Key: "insert", Value: "u"}})
	d := doc(t, bson.D{{Key: "a", Value: 1}})
	seq := kind1("documents", append(bytes.Clone(d), 0, 0, 0))
	rejected(t, "kind-1 trailing", opMsg(1, 0, kind0(body), seq))
	rejected(t, "kind-0 trailing", opMsg(1, 0, kind0(append(bytes.Clone(body), 0xff))))

	// A nested document shorter than its element leaves bytes its parent cannot read.
	inner := bsoncore.BuildDocument(nil, bsoncore.AppendInt32Element(nil, "x", 1))
	outer := bsoncore.BuildDocument(nil, bsoncore.AppendDocumentElement(nil, "a", inner))
	binary.LittleEndian.PutUint32(outer[4+3:], uint32(len(inner)-5)) //nolint:gosec // test frame
	rejected(t, "nested short", opMsg(1, 0, kind0(outer)))

	str := bsoncore.BuildDocument(nil, bsoncore.AppendStringElement(nil, "s", "abc"))
	str[len(str)-2] = 'x' // string without its null byte
	rejected(t, "string null", opMsg(1, 0, kind0(str)))
	boolean := bsoncore.BuildDocument(nil, bsoncore.AppendBooleanElement(nil, "b", true))
	boolean[len(boolean)-2] = 2
	rejected(t, "boolean 2", opMsg(1, 0, kind0(boolean)))
}

func TestReadMessageEOF(t *testing.T) {
	if _, err := read(nil); err != io.EOF {
		t.Fatalf("empty: %v", err)
	}
	b := opMsg(1, 0, kind0(doc(t, bson.D{{Key: "ping", Value: 1}})))
	for _, n := range []int{3, 20} {
		if _, err := read(b[:n]); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("cut at %d: %v", n, err)
		}
	}
	// Memory follows the bytes that arrive, not the declared length.
	binary.LittleEndian.PutUint32(b, MaxMessage)
	var err error
	if grew := heapGrowth(func() { _, err = read(b) }); grew > 1<<20 || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("declared %d: allocated %d bytes, err %v", MaxMessage, grew, err)
	}
}

func TestAppendMsg(t *testing.T) {
	body := doc(t, bson.D{{Key: "ok", Value: 1.0}})
	b := AppendMsg([]byte("x"), 11, 7, MoreToCome, body)
	m, err := read(b[1:])
	if err != nil || m.RequestID != 11 || m.ResponseTo != 7 || m.Flags != MoreToCome || !bytes.Equal(m.Body, body) {
		t.Fatalf("%v %+v", err, m)
	}
}

func TestAppendOpReply(t *testing.T) {
	d := doc(t, bson.D{{Key: "ismaster", Value: true}, {Key: "ok", Value: 1.0}})
	b := AppendOpReply(nil, 12, 3, d)
	le := binary.LittleEndian
	if int(le.Uint32(b)) != len(b) || le.Uint32(b[4:]) != 12 || le.Uint32(b[8:]) != 3 || le.Uint32(b[12:]) != uint32(OpReply) ||
		le.Uint32(b[16:]) != 0 || le.Uint64(b[20:]) != 0 || le.Uint32(b[28:]) != 0 || le.Uint32(b[32:]) != 1 || !bytes.Equal(b[36:], d) {
		t.Fatalf("reply %x", b)
	}
}

func TestReadSequenceLimits(t *testing.T) {
	body := kind0(doc(t, bson.D{{Key: "insert", Value: "u"}}))
	empty := bsoncore.BuildDocument(nil)
	docs := func(n int) [][]byte { return slices.Repeat([][]byte{empty}, n) }
	if _, err := read(opMsg(1, 0, body, kind1("documents", docs(maxDocuments/2)...), kind1("x", docs(maxDocuments/2)...))); err != nil {
		t.Fatalf("%d documents: %v", maxDocuments, err)
	}
	rejected(t, "documents", opMsg(1, 0, body, kind1("documents", docs(maxDocuments/2)...), kind1("x", docs(maxDocuments/2+1)...)))
	if _, err := read(opMsg(1, 0, append([][]byte{body}, slices.Repeat([][]byte{kind1("")}, maxSequences)...)...)); err != nil {
		t.Fatalf("%d sequences: %v", maxSequences, err)
	}
	rejected(t, "sequences", opMsg(1, 0, append([][]byte{body}, slices.Repeat([][]byte{kind1("")}, maxSequences+1)...)...))

	// A frame full of empty documents or sections costs the frame (read in
	// pieces and joined) plus at most maxDocuments slice headers.
	for name, b := range map[string][]byte{
		"documents": opMsg(1, 0, body, kind1("documents", docs(8<<20/5)...)),
		"sections":  opMsg(1, 0, append([][]byte{body}, slices.Repeat([][]byte{kind1("")}, 8<<20/6)...)...),
	} {
		grew := heapGrowth(func() { rejected(t, name, b) })
		if limit := uint64(2*len(b) + 16<<20); grew > limit {
			t.Errorf("%s: allocated %d bytes, limit %d", name, grew, limit)
		}
	}
}
