package mongodb

import (
	"bytes"
	"errors"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"
)

func opQuery(ns string, docs ...[]byte) []byte {
	parts := [][]byte{le32(0), append([]byte(ns), 0), le32(0), le32(-1)}
	return frame(OpQuery, 3, append(parts, docs...)...)
}

func TestReadLegacyOpcodes(t *testing.T) {
	body := doc(t, bson.D{{Key: "ping", Value: 1}})
	for _, op := range []int32{OpReply, 2001, 2002, 2003, 2005, 2006, 2007, 9999} {
		b := frame(op, 1, le32(0), kind0(body))
		if _, err := ReadMessage(&failReader{t: t, r: bytes.NewReader(b)}); !errors.Is(err, ErrRejected) {
			t.Errorf("opcode %d: err %v", op, err)
		}
	}
	for _, name := range []string{"isMaster", "ismaster", "hello"} {
		q := doc(t, bson.D{{Key: name, Value: 1}, {Key: "client", Value: bson.D{{Key: "app", Value: "x"}}}})
		m, err := read(opQuery("admin.$cmd", q))
		if err != nil || m.OpCode != OpQuery || !bytes.Equal(m.Body, q) {
			t.Fatalf("%s: %v %+v", name, err, m)
		}
	}
	hello := doc(t, bson.D{{Key: "isMaster", Value: 1}})
	if _, err := read(opQuery("admin.$cmd", hello, doc(t, bson.D{{Key: "x", Value: 1}}))); err != nil {
		t.Fatalf("returnFieldsSelector: %v", err)
	}
	rejected(t, "app.users", opQuery("app.users", hello))
	rejected(t, ".$cmd", opQuery(".$cmd", hello))
	rejected(t, "find", opQuery("admin.$cmd", doc(t, bson.D{{Key: "find", Value: "u"}})))
	rejected(t, "trailing", opQuery("admin.$cmd", hello, []byte{1}))
	rejected(t, "no doc", opQuery("admin.$cmd"))
	rejected(t, "empty doc", opQuery("admin.$cmd", bsoncore.BuildDocument(nil)))
	rejected(t, "deep", opQuery("admin.$cmd", bsoncore.BuildDocument(nil,
		bsoncore.AppendInt32Element(nil, "hello", 1), bsoncore.AppendDocumentElement(nil, "a", nested(maxDepth, false)))))
	rejected(t, "ns cut", frame(OpQuery, 1, le32(0), []byte("admin.$cmd")))
}
