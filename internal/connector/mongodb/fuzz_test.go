package mongodb

import (
	"bytes"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// FuzzOPMSG feeds arbitrary client bytes through ReadMessage and the command
// text: no input panics, an accepted message re-reads from its Raw, and the
// text scan stays a lower bound of the body's text.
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
		_, _ = CommandText(m)
		scanBelowText(t, m.Body)
		again, err := ReadMessage(bytes.NewReader(m.Raw))
		if err != nil || !bytes.Equal(again.Body, m.Body) || len(again.Seqs) != len(m.Seqs) {
			t.Fatalf("raw does not re-read: %v", err)
		}
	})
}
