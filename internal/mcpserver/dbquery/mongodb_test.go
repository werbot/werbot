package dbquery

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/werbot/werbot/internal/connector/mongodb"
)

// extDoc is the document of a relaxed Extended JSON text.
func extDoc(text string) bson.Raw {
	var d bson.Raw
	if err := bson.UnmarshalExtJSON([]byte(text), false, &d); err != nil {
		panic(err)
	}
	return d
}

// mongoPool is a pool whose streams answer every OP_MSG with the document
// of the relaxed Extended JSON answer gives for the command; rec keeps the
// commands, as relaxed Extended JSON, and refuses replies to a wrong id.
func mongoPool(t *testing.T, answer func(cmd string) string) (*Pool, *recorder) {
	t.Helper()
	rec := &recorder{}
	p, _ := pipePool(t, func(c net.Conn) {
		for id := int32(100); ; id++ {
			m, err := mongodb.ReadMessage(c)
			if err != nil || m.OpCode != mongodb.OpMsg {
				return
			}
			cmd := m.Body.String()
			if b, err := bson.MarshalExtJSON(m.Body, false, false); err == nil {
				cmd = string(b)
			}
			rec.add(cmd)
			if _, err := c.Write(mongodb.AppendMsg(nil, id, m.RequestID, 0, extDoc(answer(cmd)))); err != nil {
				return
			}
		}
	})
	return p, rec
}

func TestDBQueryMongo(t *testing.T) {
	p, rec := mongoPool(t, func(cmd string) string {
		switch cmd {
		case `{"find":"u","$db":"app"}`:
			return `{"cursor":{"firstBatch":[{"_id":1,"name":"alice"},{"_id":2,"at":{"$date":"2026-01-02T03:04:05Z"}}],"id":{"$numberLong":"0"},"ns":"app.u"},"ok":1}`
		case `{"find":"big","$db":"app"}`:
			return `{"cursor":{"firstBatch":[{"_id":1}],"id":{"$numberLong":"7"},"ns":"app.big"},"ok":1}`
		}
		return `{"n":1,"ok":1}`
	})
	res, err := nosqlQuery(t, p, "mongodb", `{"find":"u","$db":"app"}`, 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{"document"}, RowCount: 2,
		Rows: [][]any{{`{"_id":1,"name":"alice"}`}, {`{"_id":2,"at":{"$date":"2026-01-02T03:04:05Z"}}`}}}, res)

	res, err = nosqlQuery(t, p, "mongodb", `{"find":"big","$db":"app"}`, 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{"document"}, Rows: [][]any{{`{"_id":1}`}}, RowCount: 1, Truncated: true}, res)

	res, err = nosqlQuery(t, p, "mongodb", `{"insert":"u","documents":[{"a":1}],"$db":"app"}`, 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{"result"}, Rows: [][]any{{`{"n":1,"ok":1}`}}, RowCount: 1}, res)

	assert.Equal(t, []string{
		`{"find":"u","$db":"app"}`,
		`{"find":"big","$db":"app"}`,
		`{"killCursors":"big","cursors":[7],"$db":"app"}`,
		`{"insert":"u","documents":[{"a":1}],"$db":"app"}`,
	}, rec.all(), "an open cursor is killed, never read further")
}

func TestDBQueryMongoMaxRows(t *testing.T) {
	p, rec := mongoPool(t, func(string) string {
		return `{"cursor":{"firstBatch":[{"a":1},{"a":2},{"a":3}],"id":{"$numberLong":"0"},"ns":"app.u"},"ok":1}`
	})
	res, err := nosqlQuery(t, p, "mongodb", `{"find":"u","$db":"app"}`, 2)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{"document"}, Rows: [][]any{{`{"a":1}`}, {`{"a":2}`}}, RowCount: 2, Truncated: true}, res)
	assert.Len(t, rec.all(), 1, "a closed cursor needs no killCursors")
}

func TestDBQueryMongoRefusals(t *testing.T) {
	p, rec := mongoPool(t, func(cmd string) string {
		if cmd == `{"drop":"u","$db":"app"}` {
			return `{"ok":0,"code":13,"codeName":"Unauthorized","errmsg":"werbot: query denied: not allowed (destructive)"}`
		}
		return `{"ok":0,"errmsg":"ns does not exist","code":26,"codeName":"NamespaceNotFound"}`
	})
	res, err := nosqlQuery(t, p, "mongodb", `{"drop":"u","$db":"app"}`, 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusDenied, Message: "werbot: query denied: not allowed (destructive)"}, res)

	_, err = nosqlQuery(t, p, "mongodb", `{"count":"nope","$db":"app"}`, 0)
	require.EqualError(t, err, "mongodb error 26 (NamespaceNotFound): ns does not exist")
	assert.Len(t, rec.all(), 2)
}

// The command is built from the text as strictly as the classifier reads
// it: one valid UTF-8 JSON document with a string $db; anything else never
// reaches the gateway.
func TestDBQueryMongoBadText(t *testing.T) {
	p, rec := mongoPool(t, func(string) string { return `{"ok":1}` })
	for text, want := range map[string]string{
		`{"find":"u"}`:                          `mongodb: "$db" is required`,
		`{"find":"u","$db":1}`:                  `mongodb: "$db" is required`,
		`{"find":"u","$db":""}`:                 `mongodb: "$db" is required`,
		`{"ping":1,"$db":"a"} {"drop":"u"}`:     "mongodb: command text must be one JSON document",
		"{\"ping\":1,\"$db\":\"a\xff\"}":        "mongodb: invalid UTF-8 in command",
		`{"find":"u","$db":"a","x":{"$oid"`:     "mongodb: command text must be one JSON document",
		`{"find":"u","$db":"a","x":{"$oid":1}}`: "",
	} {
		_, err := nosqlQuery(t, p, "mongodb", text, 0)
		require.Error(t, err, text)
		if want != "" {
			assert.EqualError(t, err, want, text)
		}
	}
	assert.Empty(t, rec.all())
}

// An open cursor without a string ns is an error, never a panic.
func TestDBQueryMongoCursorWithoutNS(t *testing.T) {
	for _, ns := range []string{``, `,"ns":1`} {
		p, rec := mongoPool(t, func(string) string {
			return `{"cursor":{"firstBatch":[{"a":1}],"id":{"$numberLong":"7"}` + ns + `},"ok":1}`
		})
		_, err := nosqlQuery(t, p, "mongodb", `{"find":"u","$db":"app"}`, 0)
		require.ErrorIs(t, err, errMongoNS)
		assert.Len(t, rec.all(), 1, "no killCursors")
	}
}
