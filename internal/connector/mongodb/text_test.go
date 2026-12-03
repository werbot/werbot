package mongodb

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"

	"github.com/werbot/werbot/internal/platform/sqlclass"
)

func message(t *testing.T, body bson.D, seqs ...[]byte) Message {
	t.Helper()
	m, err := read(opMsg(1, 0, append([][]byte{kind0(doc(t, body))}, seqs...)...))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func text(t *testing.T, m Message) string {
	t.Helper()
	s, err := CommandText(m)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCommandText(t *testing.T) {
	session := bson.D{{Key: "id", Value: bson.Binary{Subtype: 4, Data: make([]byte, 16)}}}
	d := doc(t, bson.D{{Key: "a", Value: 1}})
	insert := message(t, bson.D{{Key: "insert", Value: "u"}, {Key: "lsid", Value: session}, {Key: "txnNumber", Value: int64(1)},
		{Key: "$db", Value: "app"}, {Key: "$clusterTime", Value: bson.D{{Key: "t", Value: 1}}}, {Key: "autocommit", Value: false},
		{Key: "startTransaction", Value: true}, {Key: "$readPreference", Value: bson.D{{Key: "mode", Value: "primary"}}},
		{Key: "apiVersion", Value: "1"}, {Key: "apiStrict", Value: true}, {Key: "apiDeprecationErrors", Value: true}},
		kind1("documents", d, d, d))
	if got, want := text(t, insert), `{"insert":"u","$db":"app","documents":3}`; got != want {
		t.Fatalf("insert: %s, want %s", got, want)
	}
	if got := text(t, insert); got != text(t, insert) {
		t.Fatal("two calls differ")
	}

	inline := message(t, bson.D{{Key: "insert", Value: "u"}, {Key: "documents", Value: bson.A{bson.D{}, bson.D{}}}, {Key: "$db", Value: "app"}})
	if got, want := text(t, inline), `{"insert":"u","documents":2,"$db":"app"}`; got != want {
		t.Fatalf("inline documents: %s, want %s", got, want)
	}

	del := message(t, bson.D{{Key: "delete", Value: "u"}, {Key: "$db", Value: "app"}},
		kind1("deletes", doc(t, bson.D{{Key: "q", Value: bson.D{}}, {Key: "limit", Value: 0}})))
	if got, want := text(t, del), `{"delete":"u","$db":"app","deletes":[{"q":{},"limit":0}]}`; got != want {
		t.Fatalf("delete: %s, want %s", got, want)
	}

	// Relaxed Extended JSON keeps key order and plain numbers.
	if got, want := text(t, message(t, bson.D{{Key: "find", Value: "u"}, {Key: "filter", Value: bson.D{{Key: "n", Value: int64(5)}}},
		{Key: "$db", Value: "app"}})), `{"find":"u","filter":{"n":5},"$db":"app"}`; got != want {
		t.Fatalf("find: %s, want %s", got, want)
	}
}

func TestCommandTextMasksPwd(t *testing.T) {
	user := message(t, bson.D{{Key: "createUser", Value: "bob"}, {Key: "pwd", Value: "s3cr3t-pw"},
		{Key: "roles", Value: bson.A{bson.D{{Key: "role", Value: "read"}, {Key: "pwd", Value: "n3sted-pw"}}}},
		{Key: "$db", Value: "admin"}})
	got := text(t, user)
	if strings.Contains(got, "s3cr3t-pw") || strings.Contains(got, "n3sted-pw") {
		t.Fatal("pwd not masked")
	}
	if want := `{"createUser":"bob","pwd":"[masked]","roles":[{"role":"read","pwd":"[masked]"}],"$db":"admin"}`; got != want {
		t.Fatal("createUser text differs from the masked form")
	}
	scope := message(t, bson.D{{Key: "find", Value: "u"}, {Key: "filter", Value: bson.D{{Key: "$where",
		Value: bson.CodeWithScope{Code: "f()", Scope: bson.D{{Key: "pwd", Value: "sc0pe-pw"}, {Key: "n", Value: 1}}}}}}})
	got = text(t, scope)
	if strings.Contains(got, "sc0pe-pw") || !strings.Contains(got, `{"$code":"f()","$scope":{"pwd":"[masked]","n":1}}`) {
		t.Fatal("pwd in a code-with-scope scope not masked")
	}
	seqPwd := message(t, bson.D{{Key: "x", Value: 1}}, kind1("ops", doc(t, bson.D{{Key: "pwd", Value: "s3q-pw"}})))
	if got := text(t, seqPwd); strings.Contains(got, "s3q-pw") || got != `{"x":1,"ops":[{"pwd":"[masked]"}]}` {
		t.Fatal("pwd in a sequence not masked")
	}
}

func TestCommandTextKeepsNonStringPwd(t *testing.T) {
	fn := bson.D{{Key: "$function", Value: bson.D{{Key: "body", Value: "f"}, {Key: "args", Value: bson.A{}}, {Key: "lang", Value: "js"}}}}
	m := message(t, bson.D{{Key: "aggregate", Value: "u"},
		{Key: "pipeline", Value: bson.A{bson.D{{Key: "$addFields", Value: bson.D{{Key: "pwd", Value: fn}, {Key: "x", Value: bson.D{{Key: "pwd", Value: "s3cr3t-pw"}}}}}}}},
		{Key: "pwd", Value: bson.A{"a"}}, {Key: "$db", Value: "app"}})
	got := text(t, m)
	if strings.Contains(got, "s3cr3t-pw") {
		t.Fatal("string pwd not masked")
	}
	want := `{"aggregate":"u","pipeline":[{"$addFields":{"pwd":{"$function":{"body":"f","args":[],"lang":"js"}},"x":{"pwd":"[masked]"}}}],"pwd":["a"],"$db":"app"}`
	if got != want {
		t.Fatalf("text %s, want %s", got, want)
	}
}

func TestCommandTextTooLarge(t *testing.T) {
	ctl := func(n int) string { return strings.Repeat("\x01", n) }
	for _, n := range []int{40 << 20, maxTextBSON - 64, sqlclass.MaxText/6 + 1} {
		m := message(t, bson.D{{Key: "find", Value: "u"}, {Key: "filter", Value: bson.D{{Key: "s", Value: ctl(n)}}}})
		var err error
		grew := heapGrowth(func() { _, err = CommandText(m) })
		if !errors.Is(err, ErrTextTooLarge) {
			t.Fatalf("string %d: err %v", n, err)
		}
		// Refused before Extended JSON: about the command document only.
		if limit := uint64(3 * maxTextBSON); grew > limit {
			t.Errorf("string %d: allocated %d bytes, limit %d", n, grew, limit)
		}
	}
	// Floods of short values: the scan counts their shortest Extended JSON
	// form, so they are refused before the text is built.
	flood := func(elem []byte, n int) Message {
		d := bsoncore.BuildDocument(nil, slices.Repeat(elem, n))
		return Message{Body: bsoncore.BuildDocument(nil, bsoncore.AppendStringElement(nil, "find", "u"), bsoncore.AppendDocumentElement(nil, "filter", d))}
	}
	date := bsoncore.AppendDateTimeElement(nil, "", 0)
	for name, m := range map[string]Message{
		"undefined": flood([]byte{byte(bsoncore.TypeUndefined), 0}, maxTextBSON/2-64),
		"minKey":    flood([]byte{byte(bsoncore.TypeMinKey), 0}, maxTextBSON/2-64),
		"null":      flood([]byte{byte(bsoncore.TypeNull), 0}, maxTextBSON/2-64),
		"date":      flood(date, maxTextBSON/len(date)-64),
	} {
		var err error
		grew := heapGrowth(func() { _, err = CommandText(m) })
		if !errors.Is(err, ErrTextTooLarge) {
			t.Fatalf("%s: err %v", name, err)
		}
		if grew > 16<<20 {
			t.Errorf("%s: allocated %d bytes, limit %d", name, grew, 16<<20)
		}
	}
	// Doubles print longer than their shortest form: the text length refuses them.
	doubles := bsoncore.BuildArray(nil, slices.Repeat([]bsoncore.Value{{Type: bsoncore.TypeDouble,
		Data: bsoncore.AppendDouble(nil, -1.2345678901234567e+300)}}, 50_000)...)
	m := Message{Body: bsoncore.BuildDocument(nil, bsoncore.AppendStringElement(nil, "find", "u"), bsoncore.AppendArrayElement(nil, "a", doubles))}
	if _, err := CommandText(m); !errors.Is(err, ErrTextTooLarge) {
		t.Fatalf("doubles: err %v", err)
	}

	big := make([]byte, 40<<20)
	m = message(t, bson.D{{Key: "insert", Value: "u"}, {Key: "$db", Value: "app"}},
		kind1("documents", doc(t, bson.D{{Key: "b", Value: bson.Binary{Data: big}}})))
	if got := text(t, m); got != `{"insert":"u","$db":"app","documents":1}` {
		t.Fatalf("documents counted against the limit: %s", got)
	}
}

func TestCommandTextInvalidUTF8(t *testing.T) {
	bad := string([]byte{'a', 0xff})
	for name, m := range map[string]Message{
		"string":   message(t, bson.D{{Key: "find", Value: "u"}, {Key: "filter", Value: bson.D{{Key: "s", Value: bad}}}}),
		"key":      message(t, bson.D{{Key: "find", Value: "u"}, {Key: "filter", Value: bson.D{{Key: bad, Value: 1}}}}),
		"sequence": message(t, bson.D{{Key: "update", Value: "u"}}, kind1(bad, doc(t, bson.D{{Key: "q", Value: bson.D{}}}))),
		"regex":    message(t, bson.D{{Key: "find", Value: "u"}, {Key: "r", Value: bson.Regex{Pattern: bad}}}),
		"code":     message(t, bson.D{{Key: "find", Value: "u"}, {Key: "c", Value: bson.CodeWithScope{Code: bson.JavaScript(bad), Scope: bson.D{}}}}),
	} {
		if _, err := CommandText(m); err == nil || errors.Is(err, ErrTextTooLarge) {
			t.Errorf("%s: err %v", name, err)
		}
	}
	if got := text(t, message(t, bson.D{{Key: "find", Value: "\ufffd"}})); got != `{"find":"`+"\ufffd"+`"}` {
		t.Fatalf("valid U+FFFD: %s", got)
	}
}

func TestCommandTextMalformed(t *testing.T) {
	if _, err := CommandText(Message{Body: bson.Raw{5, 0, 0, 0, 1}}); err == nil {
		t.Fatal("malformed body accepted")
	}
	if _, err := CommandText(Message{Body: bson.Raw{9, 0, 0, 0, 0x10, 'a', 0, 1, 0}}); err == nil {
		t.Fatal("cut element accepted")
	}
}
