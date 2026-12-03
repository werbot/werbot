package mongodb

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

const (
	cRead        = shellclass.Read
	cWrite       = shellclass.Write
	cDestructive = shellclass.Destructive
	cPrivilege   = shellclass.Privilege
	cSecrets     = shellclass.Secrets
	cOpaque      = shellclass.Opaque
)

func classify(text string, secretTables ...string) sqlclass.Result {
	return sqlclass.Classify(Dialect, text, sqlclass.Options{SecretTables: secretTables})
}

type classCase struct {
	text           string
	classes        []shellclass.Class
	tables, writes []string
}

func checkCases(t *testing.T, cases []classCase, secretTables ...string) {
	t.Helper()
	for _, c := range cases {
		r := classify(c.text, secretTables...)
		assert.Equal(t, c.classes, r.Classes, "classes %s", c.text)
		assert.Equal(t, c.tables, r.Tables, "tables %s", c.text)
		assert.Equal(t, c.writes, r.WriteTables, "write tables %s", c.text)
		if !slices.Equal(r.Classes, cls(cOpaque)) {
			assert.Equal(t, 1, r.Statements, c.text)
		}
	}
}

func cls(c ...shellclass.Class) []shellclass.Class { return c }
func tbl(t ...string) []string                     { return t }

func TestClassifyMongo(t *testing.T) {
	checkCases(t, []classCase{
		{`{"find":"users","filter":{"a":1},"$db":"app"}`, cls(cRead), tbl("app.users"), nil},
		{`{"aggregate":"orders","pipeline":[{"$lookup":{"from":"users","localField":"u","foreignField":"_id","as":"x"}},{"$out":"report"}],"$db":"app"}`,
			cls(cWrite), tbl("app.orders", "app.report", "app.users"), tbl("app.report")},
		{`{"aggregate":"o","pipeline":[{"$merge":{"into":{"db":"bi","coll":"r"}}}],"$db":"app"}`, cls(cWrite), tbl("app.o", "bi.r"), tbl("bi.r")},
		{`{"aggregate":"o","pipeline":[{"$merge":"r"}],"$db":"app"}`, cls(cWrite), tbl("app.o", "app.r"), tbl("app.r")},
		{`{"aggregate":"o","pipeline":[{"$merge":{"into":"r","whenMatched":[{"$set":{"a":1}}]}}],"$db":"app"}`, cls(cWrite), tbl("app.o", "app.r"), tbl("app.r")},
		{`{"aggregate":"o","pipeline":[{"$out":{"db":"bi","coll":"r"}}],"$db":"app"}`, cls(cWrite), tbl("app.o", "bi.r"), tbl("bi.r")},
		{`{"find":"u","filter":{"$where":"1"},"$db":"app"}`, cls(cOpaque, cRead), tbl("app.u"), nil},
		{`{"find":"u","filter":{"$expr":{"$function":{"body":"f","args":[],"lang":"js"}}},"$db":"app"}`, cls(cOpaque, cRead), tbl("app.u"), nil},
		{`{"aggregate":"u","pipeline":[{"$group":{"_id":1,"x":{"$accumulator":{}}}}],"$db":"app"}`, cls(cOpaque, cRead), tbl("app.u"), nil},
		{`{"mapReduce":"u","map":"f","$db":"app"}`, cls(cOpaque), nil, nil},
		{`{"nope":1}`, cls(cOpaque), nil, nil},
		{`{`, cls(cOpaque), nil, nil},
		{`{"delete":"u","deletes":[{"q":{},"limit":0}],"$db":"app"}`, cls(cDestructive), tbl("app.u"), tbl("app.u")},
		{`{"delete":"u","deletes":[{"limit":0}],"$db":"app"}`, cls(cDestructive), tbl("app.u"), tbl("app.u")},
		{`{"delete":"u","deletes":[{"q":{"a":1},"limit":1}],"$db":"app"}`, cls(cWrite), tbl("app.u"), tbl("app.u")},
		{`{"update":"u","updates":[{"q":{},"u":{"$set":{"x":1}}}],"$db":"app"}`, cls(cDestructive), tbl("app.u"), tbl("app.u")},
		{`{"update":"u","updates":[{"q":{"a":1},"u":{"$set":{"x":1}}}],"$db":"app"}`, cls(cWrite), tbl("app.u"), tbl("app.u")},
		{`{"findAndModify":"u","query":{},"remove":true,"$db":"app"}`, cls(cDestructive), tbl("app.u"), tbl("app.u")},
		{`{"findAndModify":"u","query":{"a":1},"update":{"$set":{"b":1}},"$db":"app"}`, cls(cWrite), tbl("app.u"), tbl("app.u")},
		{`{"insert":"u","documents":2,"$db":"app"}`, cls(cWrite), tbl("app.u"), tbl("app.u")},
		{`{"drop":"u","$db":"app"}`, cls(cDestructive), tbl("app.u"), tbl("app.u")},
		{`{"dropDatabase":1,"$db":"app"}`, cls(cDestructive), tbl("app"), tbl("app")},
		{`{"createUser":"bob","pwd":"[masked]","roles":[],"$db":"admin"}`, cls(cPrivilege), nil, nil},
		{`{"replSetReconfig":{}}`, cls(cPrivilege), nil, nil},
		{`{"killOp":1,"op":5,"$db":"admin"}`, cls(cPrivilege), nil, nil},
		{`{"aggregate":1,"pipeline":[{"$currentOp":{}}],"cursor":{},"$db":"admin"}`, cls(cPrivilege), tbl("admin"), nil},
		{`{"explain":{"delete":"u","deletes":[{"q":{}}]},"$db":"app"}`, cls(cDestructive), tbl("app.u"), tbl("app.u")},
		{`{"explain":{"find":"u","filter":{"a":1}},"verbosity":"queryPlanner","$db":"app"}`, cls(cRead), tbl("app.u"), nil},
		{`{"find":"system.users","$db":"admin"}`, cls(cRead, cSecrets), tbl("admin.system.users"), nil},
		{`{"aggregate":"u","pipeline":[{"$lookup":{"from":"system.roles","as":"r","pipeline":[]}}],"$db":"admin"}`,
			cls(cRead, cSecrets), tbl("admin.system.roles", "admin.u"), nil},
		{`{"bulkWrite":1,"ops":[{"delete":0,"filter":{}}],"nsInfo":[{"ns":"app.u"}],"$db":"admin"}`, cls(cDestructive), tbl("app.u"), tbl("app.u")},
		{`{"bulkWrite":1,"ops":[{"insert":0,"document":{"a":1}},{"update":1,"filter":{"a":1},"updateMods":{"$set":{"b":1}}}],"nsInfo":[{"ns":"app.u"},{"ns":"bi.r"}],"$db":"admin"}`,
			cls(cWrite), tbl("app.u", "bi.r"), tbl("app.u", "bi.r")},
		{`{"getMore":{"$numberLong":"5"},"collection":"u","$db":"app"}`, cls(cRead), tbl("app.u"), nil},
		{`{"listCollections":1,"$db":"app"}`, cls(cRead), tbl("app"), nil},
		{`{"ping":1}`, cls(cRead), nil, nil},
		{`{"hello":1,"$db":"admin"}`, cls(cRead), nil, nil},
		{`{"listDatabases":1,"$db":"admin"}`, cls(cRead), nil, nil},
		{`{"create":"v","viewOn":"src","pipeline":[{"$lookup":{"from":"x","as":"y","localField":"a","foreignField":"b"}}],"$db":"app"}`,
			cls(cWrite), tbl("app.src", "app.v", "app.x"), tbl("app.v")},
		{`{"aggregate":"u","pipeline":[{"$graphLookup":{"from":"g","startWith":"$a","connectFromField":"a","connectToField":"b","as":"c"}},{"$unionWith":"w"},{"$unionWith":{"coll":"w2","pipeline":[{"$lookup":{"from":"l","as":"z","localField":"a","foreignField":"b"}}]}},{"$facet":{"f":[{"$lookup":{"from":"fa","as":"q","localField":"a","foreignField":"b"}}]}}],"$db":"app"}`,
			cls(cRead), tbl("app.fa", "app.g", "app.l", "app.u", "app.w", "app.w2"), nil},
		{`{"aggregate":"u","pipeline":[{"$changeStream":{}}],"$db":"app"}`, cls(cRead), tbl("app.u"), nil},
		{`{"aggregate":"u","pipeline":[{"$match":{"name":{"$regex":"^a","$options":"i"}}},{"$limit":1}],"$db":"app"}`, cls(cRead), tbl("app.u"), nil},
		{`{"renameCollection":"app.a","to":"app.b","dropTarget":true,"$db":"admin"}`, cls(cDestructive), tbl("app.a", "app.b"), tbl("app.a", "app.b")},
		{`{"createIndexes":"u","indexes":[{"key":{"a":1},"name":"a"}],"$db":"app"}`, cls(cWrite), tbl("app.u"), tbl("app.u")},
	})
	checkCases(t, []classCase{
		{`{"find":"tokens","$db":"app"}`, cls(cRead, cSecrets), tbl("app.tokens"), nil},
		{`{"find":"users","$db":"app"}`, cls(cRead), tbl("app.users"), nil},
	}, "app.tok*")
}

// TestClassifyMongoNamespaces: namespaces outside $db are full namespaces;
// a key twice (also a body field equal to a kind-1 identifier) and a
// collection name with "/" add opaque (G12).
func TestClassifyMongoNamespaces(t *testing.T) {
	checkCases(t, []classCase{
		{`{"renameCollection":"app.a","to":"other.b","$db":"admin"}`, cls(cWrite), tbl("app.a", "other.b"), tbl("app.a", "other.b")},
		{`{"bulkWrite":1,"ops":[{"insert":0,"document":{}}],"nsInfo":[{"ns":"other.x"}],"$db":"admin"}`, cls(cWrite), tbl("other.x"), tbl("other.x")},
		{`{"find":"a","find":"b","$db":"app"}`, cls(cOpaque, cRead), tbl("app.a"), nil},
		{`{"find":"a","$db":"app","$db":"other"}`, cls(cOpaque, cRead), tbl("app.a"), nil},
		{`{"find":"a/b","$db":"app"}`, cls(cOpaque, cRead), nil, nil},
		{`{"aggregate":"u","pipeline":[{"$out":"x/y"}],"$db":"app"}`, cls(cOpaque, cWrite), tbl("app.u"), nil},
		{`{"renameCollection":"app.a","to":"other.b/c","$db":"admin"}`, cls(cOpaque, cWrite), tbl("app.a"), tbl("app.a")},
		{`{"renameCollection":"app","to":"other.b","$db":"admin"}`, cls(cOpaque, cWrite), tbl("other.b"), tbl("other.b")},
		{`{"bulkWrite":1,"ops":[{"insert":0,"document":{}}],"nsInfo":[],"$db":"admin"}`, cls(cOpaque, cWrite), nil, nil},
		{`{"bulkWrite":1,"ops":[{"insert":0,"document":{}}],"nsInfo":[{"ns":"a/b.c"}],"$db":"admin"}`, cls(cOpaque, cWrite), nil, nil},
	})

	dup := func(name string, body bson.D, seq []byte) {
		t.Helper()
		r := Classifier{}.Classify(text(t, message(t, body, seq)), sqlclass.Options{})
		assert.Contains(t, r.Classes, cOpaque, name)
	}
	d := doc(t, bson.D{{Key: "a", Value: 1}})
	dup("documents", bson.D{{Key: "insert", Value: "u"}, {Key: "documents", Value: bson.A{bson.D{}}}, {Key: "$db", Value: "app"}}, kind1("documents", d))
	dup("updates", bson.D{{Key: "update", Value: "u"}, {Key: "updates", Value: bson.A{bson.D{{Key: "q", Value: bson.D{{Key: "a", Value: 1}}}}}}, {Key: "$db", Value: "app"}},
		kind1("updates", doc(t, bson.D{{Key: "q", Value: bson.D{}}})))

	assert.False(t, Known("applyOps"))
	assert.False(t, Known("mapReduce"))
	for _, name := range []string{"find", "aggregate", "bulkWrite", "renameCollection", "explain", "replSetGetStatus", "createUser", "ismaster"} {
		assert.True(t, Known(name), name)
	}
}

// TestClassifyMongoWrapperKeys: client documents whose keys look like
// Extended JSON wrappers change type when their text is parsed back; such a
// value never hides JavaScript, a collection or a pipeline stage (T3 carry).
func TestClassifyMongoWrapperKeys(t *testing.T) {
	scope := func(inner bson.D) bson.D { return bson.D{{Key: "$code", Value: "c"}, {Key: "$scope", Value: inner}} }
	where := bson.D{{Key: "$where", Value: "1"}}
	out := bson.D{{Key: "$out", Value: "evil"}}
	find := func(filter any) bson.D {
		return bson.D{{Key: "find", Value: "u"}, {Key: "filter", Value: filter}, {Key: "$db", Value: "app"}}
	}
	agg := func(stages ...any) bson.D {
		return bson.D{{Key: "aggregate", Value: "u"}, {Key: "pipeline", Value: bson.A(stages)}, {Key: "$db", Value: "app"}}
	}
	for name, body := range map[string]bson.D{
		"scope hides $where":    find(bson.D{{Key: "x", Value: scope(where)}}),
		"scope hides $function": find(bson.D{{Key: "$expr", Value: scope(bson.D{{Key: "$function", Value: bson.D{}}})}}),
		"scope as stage":        agg(scope(out)),
		"number as stage":       agg(bson.D{{Key: "$numberInt", Value: "1"}}),
		"symbol collection":     {{Key: "find", Value: bson.D{{Key: "$symbol", Value: "u"}}}, {Key: "$db", Value: "app"}},
		"symbol lookup from":    agg(bson.D{{Key: "$lookup", Value: bson.D{{Key: "from", Value: bson.D{{Key: "$symbol", Value: "secret"}}}, {Key: "as", Value: "x"}}}}),
		"symbol merge into":     agg(bson.D{{Key: "$merge", Value: bson.D{{Key: "into", Value: bson.D{{Key: "$symbol", Value: "x"}}}}}}),
		"symbol pipeline":       {{Key: "aggregate", Value: "u"}, {Key: "pipeline", Value: bson.D{{Key: "$symbol", Value: "p"}}}, {Key: "$db", Value: "app"}},
		"number filter":         {{Key: "delete", Value: "u"}, {Key: "deletes", Value: bson.A{bson.D{{Key: "q", Value: bson.D{{Key: "$numberInt", Value: "1"}}}}}}, {Key: "$db", Value: "app"}},
		"symbol ns": {{Key: "bulkWrite", Value: 1}, {Key: "ops", Value: bson.A{bson.D{{Key: "insert", Value: 0}}}},
			{Key: "nsInfo", Value: bson.A{bson.D{{Key: "ns", Value: bson.D{{Key: "$symbol", Value: "other.u"}}}}}}, {Key: "$db", Value: "admin"}},
		"javascript value": find(bson.D{{Key: "x", Value: bson.JavaScript("1")}}),
		"code with scope":  find(bson.D{{Key: "x", Value: bson.CodeWithScope{Code: "1", Scope: bson.D{}}}}),
	} {
		r := Classifier{}.Classify(text(t, message(t, body)), sqlclass.Options{})
		assert.Contains(t, r.Classes, cOpaque, name)
		assert.NotContains(t, r.Tables, "app.evil", name)
		assert.NotContains(t, r.Tables, "app.secret", name)
	}
	// Values that only look like operators stay what they are.
	for name, body := range map[string]bson.D{
		"legacy regex": find(bson.D{{Key: "n", Value: bson.D{{Key: "$regex", Value: "^a"}, {Key: "$options", Value: "i"}}}}),
		"typed values": find(bson.D{{Key: "n", Value: bson.A{bson.Regex{Pattern: "a"}, bson.DateTime(0), bson.NewObjectID(), int64(1), 1.5}}}),
		"late wrapper": find(bson.D{{Key: "n", Value: bson.D{{Key: "a", Value: 1}, {Key: "$numberInt", Value: "1"}}}}),
	} {
		assert.Equal(t, cls(cRead), Classifier{}.Classify(text(t, message(t, body)), sqlclass.Options{}).Classes, name)
	}
}

// TestClassifyMongoFailClosed: every text the classifier cannot read with
// certainty is opaque, or adds opaque to a known command.
func TestClassifyMongoFailClosed(t *testing.T) {
	for _, s := range []string{
		``, `{}`, `[]`, `1`, `"find"`, `{"find":"u"} {"drop":"u"}`, `{"find":"u"}x`, "{\"find\":\"\xff\",\"$db\":\"app\"}",
		`{"explain":{"explain":{"find":"u"}},"$db":"app"}`, `{"explain":1,"$db":"app"}`, `{"explain":{"nope":1},"$db":"app"}`,
		`{"$db":"app","find":"u"}`, `{"Find":"u","$db":"app"}`, `{"applyOps":[],"$db":"admin"}`,
	} {
		assert.Equal(t, cls(cOpaque), classify(s).Classes, "%q", s)
	}
	for _, s := range []string{
		`{"find":"u"}`, `{"find":"u","$db":1}`, `{"find":"u","$db":""}`, `{"find":"u","$db":"a.b"}`, `{"find":"u","$db":"a/b"}`,
		`{"find":"","$db":"app"}`, `{"find":1,"$db":"app"}`, `{"find":"u","filter":{"a":1,"a":2},"$db":"app"}`,
		`{"aggregate":2,"pipeline":[],"$db":"app"}`, `{"aggregate":true,"pipeline":[],"$db":"app"}`, `{"aggregate":"u","pipeline":{},"$db":"app"}`,
		`{"aggregate":"u","pipeline":[1],"$db":"app"}`, `{"aggregate":"u","pipeline":[{"$listCatalog":{}}],"$db":"app"}`,
		`{"aggregate":1,"pipeline":[{"$changeStream":{"allChangesForCluster":true}}],"$db":"admin"}`,
		`{"aggregate":"u","pipeline":[{"$lookup":"x"}],"$db":"app"}`, `{"aggregate":"u","pipeline":[{"$lookup":{"from":1}}],"$db":"app"}`,
		`{"aggregate":"u","pipeline":[{"$lookup":{"from":"x","pipeline":{}}}],"$db":"app"}`, `{"aggregate":"u","pipeline":[{"$graphLookup":{}}],"$db":"app"}`,
		`{"aggregate":"u","pipeline":[{"$unionWith":{"coll":1}}],"$db":"app"}`, `{"aggregate":"u","pipeline":[{"$facet":{"f":1}}],"$db":"app"}`,
		`{"aggregate":"u","pipeline":[{"$facet":[]}],"$db":"app"}`, `{"getMore":1,"$db":"app"}`,
		`{"explain":{"find":"u","$db":"other"},"$db":"app"}`, `{"create":"v","viewOn":1,"$db":"app"}`,
		`{"find":"u","$db":"app","x":{"$code":"1"}}`, `{"find":"u","$db":"app","x":[{"$code":"1","$scope":{}}]}`,
	} {
		assert.Contains(t, classify(s).Classes, cOpaque, "%q", s)
	}
	for _, s := range []string{
		`{"delete":"u","deletes":{},"$db":"app"}`, `{"delete":"u","deletes":[1],"$db":"app"}`, `{"delete":"u","deletes":[{"q":1}],"$db":"app"}`,
		`{"findAndModify":"u","query":[],"$db":"app"}`, `{"bulkWrite":1,"ops":[{"replace":0}],"nsInfo":[{"ns":"app.u"}],"$db":"admin"}`,
		`{"bulkWrite":1,"ops":[{}],"nsInfo":[{"ns":"app.u"}],"$db":"admin"}`, `{"bulkWrite":1,"ops":[{"insert":0}],"nsInfo":[{}],"$db":"admin"}`,
		`{"aggregate":"u","pipeline":[{"$out":1}],"$db":"app"}`, `{"aggregate":"u","pipeline":[{"$out":{"db":1,"coll":"x"}}],"$db":"app"}`,
		`{"aggregate":"u","pipeline":[{"$merge":{"into":"r","whenMatched":[{"$listCatalog":{}}]}}],"$db":"app"}`,
		`{"aggregate":"u","pipeline":[{"$merge":{"into":{"db":"bi"}}}],"$db":"app"}`, `{"aggregate":"u","pipeline":[{"$merge":{}}],"$db":"app"}`,
	} {
		assert.Contains(t, classify(s).Classes, cOpaque, "%q", s)
	}
	assert.Equal(t, cls(cOpaque), classify(`{"find":"`+strings.Repeat("u", sqlclass.MaxText)+`","$db":"app"}`).Classes, "over MaxText")
}

// TestClassifyMongoResultShared: results are sorted and sqlclass-shaped.
func TestClassifyMongoResultShared(t *testing.T) {
	r := classify(`{"aggregate":"z","pipeline":[{"$unionWith":"a"},{"$unionWith":"a"},{"$out":"m"}],"$db":"app"}`)
	assert.True(t, slices.IsSorted(r.Tables))
	assert.Equal(t, tbl("app.a", "app.m", "app.z"), r.Tables)
}

func BenchmarkClassifyMongo(b *testing.B) {
	text := `{"find":"users","filter":{"$and":[{"status":"active"},{"age":{"$gte":21,"$lt":65}},{"country":{"$in":["DE","FR","NL","SE"]}},` +
		`{"email":{"$regex":"@example\\.com$","$options":"i"}},{"tags":{"$all":["a","b"]}}]},"projection":{"name":1,"email":1},"limit":10,"$db":"app"}`
	b.ReportAllocs()
	for b.Loop() {
		Classifier{}.Classify(text, sqlclass.Options{})
	}
}

// ParseText takes exactly one valid UTF-8 JSON document: the classifier
// and db_query build the same command from one text.
func TestParseText(t *testing.T) {
	raw, err := ParseText(`{"find":"u","$db":"app","n":{"$numberLong":"7"}}`)
	assert.NoError(t, err)
	assert.Equal(t, "u", raw.Lookup("find").StringValue())
	assert.Equal(t, int64(7), raw.Lookup("n").Int64())
	for text, want := range map[string]error{
		`{"ping":1} {"drop":"u"}`: errOneDocument,
		`{"ping":1`:               errOneDocument,
		"{\"a\":\"\xff\"}":        errUTF8,
	} {
		_, err := ParseText(text)
		assert.ErrorIs(t, err, want, text)
	}
	_, err = ParseText(`{"x":{"$oid":1}}`)
	assert.ErrorContains(t, err, "mongodb: ")
}
