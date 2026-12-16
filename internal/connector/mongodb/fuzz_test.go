package mongodb

import (
	"bytes"
	"slices"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// FuzzOPMSG feeds arbitrary client bytes through ReadMessage, the command
// text and the classifier: no input panics, an accepted message re-reads
// from its Raw, the text scan stays a lower bound of the body's text, and a
// text classifies into a well-formed result.
func FuzzOPMSG(f *testing.F) {
	body := doc(f, bson.D{{Key: "find", Value: "u"}, {Key: "filter", Value: bson.D{{Key: "a", Value: bson.A{1, "x"}}}}, {Key: "$db", Value: "app"}})
	user := doc(f, bson.D{{Key: "createUser", Value: "bob"}, {Key: "pwd", Value: "x"}, {Key: "$db", Value: "admin"}})
	d := doc(f, bson.D{{Key: "a", Value: 1}})
	plain := opMsg(1, 0, kind0(body))
	for _, seed := range [][]byte{
		plain,
		opMsg(2, ChecksumPresent|MoreToCome, kind0(user), kind1("documents", d, d), []byte{1, 2, 3, 4}),
		opMsg(3, ExhaustAllowed, kind0(doc(f, bson.D{{Key: "insert", Value: "u"}, {Key: "documents", Value: bson.A{bson.D{}}}}))),
		opMsg(4, 0, kind0(nested(maxDepth, true))),
		compressed(5, OpMsg, len(plain)-16, compressorZlib, zlibBytes(f, plain[16:])),
		compressed(6, OpMsg, len(plain)-16, compressorNoop, plain[16:]),
		opQuery("admin.$cmd", doc(f, bson.D{{Key: "isMaster", Value: 1}})),
		AppendOpReply(nil, 1, 2, d),
		opMsg(8, 0, kind0(doc(f, bson.D{{Key: "aggregate", Value: "o"}, {Key: "pipeline", Value: bson.A{
			bson.D{{Key: "$lookup", Value: bson.D{{Key: "from", Value: "u"}, {Key: "pipeline", Value: bson.A{bson.D{{Key: "$match", Value: bson.D{}}}}}}}},
			bson.D{{Key: "$merge", Value: bson.D{{Key: "into", Value: bson.D{{Key: "db", Value: "bi"}, {Key: "coll", Value: "r"}}}}}}}}, {Key: "$db", Value: "app"}}))),
		opMsg(9, 0, kind0(doc(f, bson.D{{Key: "bulkWrite", Value: 1}, {Key: "$db", Value: "admin"}})), kind1("ops", doc(f, bson.D{{Key: "delete", Value: 0}, {Key: "filter", Value: bson.D{}}})),
			kind1("nsInfo", doc(f, bson.D{{Key: "ns", Value: "app.u"}}))),
		opMsg(7, 0, kind0(doc(f, bson.D{{Key: "a", Value: bson.A{1.5, bson.Undefined{}, bson.MinKey{}, bson.DateTime(0), bson.Regex{Pattern: "x"},
			bson.Binary{Data: []byte("b")}, bson.CodeWithScope{Code: "c", Scope: bson.D{{Key: "pwd", Value: "p"}}}, bson.Timestamp{}}}}))),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := ReadMessage(bytes.NewReader(b))
		if err != nil {
			return
		}
		if int(m.Length) != len(m.Raw) {
			t.Fatalf("length %d, raw %d", m.Length, len(m.Raw))
		}
		if text, err := CommandText(m); err == nil {
			wellFormed(t, Classifier{}.Classify(text, sqlclass.Options{}))
		}
		scanBelowText(t, m.Body)
		again, err := ReadMessage(bytes.NewReader(m.Raw))
		if err != nil || !bytes.Equal(again.Body, m.Body) || len(again.Seqs) != len(m.Seqs) {
			t.Fatalf("raw does not re-read: %v", err)
		}
	})
}

// wellFormed checks the sqlclass result shape: classes ascending and never
// empty, tables ascending without duplicates, every write table a table.
func wellFormed(t *testing.T, r sqlclass.Result) {
	t.Helper()
	if len(r.Classes) == 0 || !slices.IsSorted(r.Classes) || !slices.IsSorted(r.Tables) || !slices.IsSorted(r.WriteTables) ||
		len(slices.Compact(slices.Clone(r.Tables))) != len(r.Tables) {
		t.Fatalf("malformed result %+v", r)
	}
	for _, w := range r.WriteTables {
		if !slices.Contains(r.Tables, w) {
			t.Fatalf("write table %q not in tables", w)
		}
	}
}

// FuzzFilterDoc feeds arbitrary bytes to FilterDoc with a cell that changes
// nothing and one that grows every value holding a digit: no input panics,
// an unchanged document is the same slice, a valid document within
// MaxFilterDepth (what ReadMessage accepts) is filtered into a valid
// document.
func FuzzFilterDoc(f *testing.F) {
	f.Add(doc(f, bson.D{{Key: "name", Value: "bob"}, {Key: "card", Value: testPAN}, {Key: "n", Value: int64(42)},
		{Key: "tags", Value: bson.A{testPAN, bson.D{{Key: "email", Value: testEmail}}}}, {Key: "f", Value: 1.5}}))
	f.Add(doc(f, bson.D{{Key: "a", Value: bson.A{bson.JavaScript("x1"), bson.Symbol("1"), bson.Binary{Data: []byte("1")},
		bson.CodeWithScope{Code: "c", Scope: bson.D{{Key: "k", Value: "1"}}}, bson.Regex{Pattern: "1"}, bson.DateTime(1), bson.Null{}}}}))
	f.Add(nested(MaxFilterDepth, true))
	f.Add(nested(MaxFilterDepth+1, false))
	grow := func(_ string, v []byte) ([]byte, error) { return bytes.ReplaceAll(v, []byte("1"), []byte("[n]")), nil }
	f.Fuzz(func(t *testing.T, b []byte) {
		if out, err := FilterDoc(b, identity); err == nil && !sameSlice(out, b) {
			t.Fatal("an unchanged document is not the same slice")
		}
		out, err := FilterDoc(b, grow)
		if !validDocument(b, 1) { // not a valid document
			return
		}
		if err != nil {
			t.Fatalf("a valid document is not filtered: %v", err)
		}
		if !validDocument(out, 1) {
			t.Fatalf("filtered into an invalid document %x", out)
		}
	})
}
