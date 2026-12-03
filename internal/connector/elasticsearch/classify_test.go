package elasticsearch

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// want is the expected classification of one request text.
type want struct {
	classes       string // comma-separated, ascending
	tables, write []string
}

func check(t *testing.T, cases map[string]want) {
	t.Helper()
	for text, w := range cases {
		r := sqlclass.Classify(Dialect, text, sqlclass.Options{})
		classes := make([]string, len(r.Classes))
		for i, c := range r.Classes {
			classes[i] = string(c)
		}
		assert.Equal(t, w.classes, strings.Join(classes, ","), text)
		assert.Equal(t, w.tables, r.Tables, "tables of %s", text)
		assert.Equal(t, w.write, r.WriteTables, "write tables of %s", text)
		if w.classes != "opaque" {
			assert.Equal(t, 1, r.Statements, text)
		}
	}
}

func tables(names ...string) []string { return names }

func TestClassifyES(t *testing.T) {
	bulk := `POST /_bulk
{"index":{"_index":"a","_id":"1"}}
{"script":"a document field, not a script"}
{"delete":{"_index":"b","_id":"2"}}
{"update":{"_index":"c","_id":"3"}}
{"script":{"source":"ctx._source.n++"}}
`
	check(t, map[string]want{
		"GET /logs/_search":                  {"read", tables("logs"), nil},
		`POST /logs,metrics/_search {"q":1}`: {"read", tables("logs", "metrics"), nil},
		`POST /_search {"query":{"script_score":{"query":{"match_all":{}},"script":{"source":"1"}}}}`: {"opaque,read", tables("*"), nil},
		`POST /logs/_search {"aggs":{"m":{"scripted_metric":{"map_script":"x"}}}}`:                    {"opaque,read", tables("logs"), nil},
		`PUT /logs/_doc/1 {"n":1}`: {"write", tables("logs"), tables("logs")},
		"DELETE /logs":             {"destructive", tables("logs"), tables("logs")},
		"DELETE /logs/_doc/1":      {"write", tables("logs"), tables("logs")},
		`POST /logs/_delete_by_query {"query":{"match_all":{}}}`: {"destructive", tables("logs"), tables("logs")},
		bulk:                                  {"opaque,write", tables("a", "b", "c"), tables("a", "b", "c")},
		"POST /a/_bulk\n{\"index\":{}}\n{}\n": {"write", tables("a"), tables("a")},
		"POST /_bulk\n{\"index\":{}}\n{}\n":   {"write", tables("*"), tables("*")},
		`POST /_reindex {"source":{"index":"a","remote":{"host":"http://x:9200"}},"dest":{"index":"b"}}`: {"egress,write", tables("a", "b"), tables("b")},
		`POST /_reindex {"source":{"index":["a","c"]},"dest":{"index":"b"}}`:                             {"write", tables("a", "b", "c"), tables("b")},
		`PUT /_cluster/settings {"persistent":{}}`:                                                       {"privilege", nil, nil},
		"GET /_security/user":                       {"privilege", nil, nil},
		"POST /_snapshot/r/s":                       {"privilege", nil, nil},
		"GET /_ilm/policy":                          {"privilege", nil, nil},
		"POST /_nodes/reload_secure_settings":       {"privilege", nil, nil},
		"POST /_tasks/n1:1/_cancel":                 {"privilege", nil, nil},
		"PUT /_scripts/s {\"script\":{}}":           {"opaque,privilege", nil, nil},
		"GET /_cluster/settings":                    {"read", nil, nil},
		"GET /_nodes/stats":                         {"read", nil, nil},
		"GET /_scripts/s":                           {"read", nil, nil},
		"GET /":                                     {"read", nil, nil},
		"HEAD /logs":                                {"read", tables("logs"), nil},
		"GET /_cat/indices?v":                       {"read", nil, nil},
		"PUT /logs":                                 {"write", tables("logs"), tables("logs")},
		`POST /_query {"query":"FROM logs"}`:        {"read", tables("*"), nil},
		`POST /_sql {"query":"SELECT * FROM logs"}`: {"read", tables("*"), nil},
		"GET /_search/template":                     {"opaque", tables("*"), nil},
		"POST /logs/_msearch/template":              {"opaque", tables("logs"), nil},
		"POST /_render/template":                    {"opaque", tables("*"), nil},
		"POST /logs/_unknown":                       {"opaque", tables("logs"), nil},
		"PATCH /logs/_doc/1":                        {"opaque", tables("logs"), nil},
		"":                                          {"opaque", nil, nil},
		"GET logs":                                  {"opaque", nil, nil},
		"POST /_msearch\n{\"index\":\"a\"}\n{}\n{\"index\":[\"b\"]}\n{}\n":        {"read", tables("a", "b"), nil},
		"POST /x/_msearch\n{}\n{}\n":                                              {"read", tables("x"), nil},
		`GET /_mget {"docs":[{"_index":"a","_id":"1"},{"_index":"b","_id":"2"}]}`: {"read", tables("a", "b"), nil},
		`GET /a/_mget {"ids":["1"]}`:                                              {"read", tables("a"), nil},
		`POST /logs/_update/1 {"script":"ctx._source.n++"}`:                       {"opaque,write", tables("logs"), tables("logs")},
		`POST /logs/_update_by_query {"query":{"match_all":{}}}`:                  {"write", tables("logs"), tables("logs")},
		"PUT /_settings {}": {"write", tables("*"), tables("*")},
		`POST /_aliases {"actions":[{"add":{"index":"a","alias":"x"}}]}`: {"write", tables("a", "x"), tables("a", "x")},
		`POST /_aliases {"actions":[{"remove_index":{"index":"a"}}]}`:    {"destructive,write", tables("a"), tables("a")},
		"GET /_search/scroll": {"read", nil, nil},
		"GET /logs/_doc/1":    {"read", tables("logs"), nil},
	})
}

// TestClassifyESBodies: bodies the classifier cannot read and the source
// query parameter are opaque (Ruling G14). Content-Type and Content-Encoding
// are judged by ReadableBody in the connector (TestReadableBody).
func TestClassifyESBodies(t *testing.T) {
	check(t, map[string]want{
		"POST /logs/_search {not json":                                                         {"opaque,read", tables("logs"), nil},
		`POST /logs/_search {"a":1} {"b":2}`:                                                   {"opaque,read", tables("logs"), nil},
		"POST /logs/_search?source=%7B%7D":                                                     {"opaque,read", tables("logs"), nil},
		"GET /logs/_search?source=x&source_content_type=a/b":                                   {"opaque,read", tables("logs"), nil},
		"GET /logs/_search?a=%zz":                                                              {"opaque", nil, nil},
		"POST /_bulk\n{\"index\":{\"_index\":\"a\"}}\n":                                        {"opaque,write", tables("*", "a"), tables("*", "a")},
		"POST /_bulk\n{\"index\":{\"_index\":\"a\"}}\n{}\n\n{\"delete\":{\"_index\":\"b\"}}\n": {"opaque,write", tables("*", "a"), tables("*", "a")},
		"POST /_bulk\n{\"index\":{\"_index\":\"a\"},\"delete\":{\"_index\":\"b\"}}\n{}\n":      {"opaque,write", tables("*"), tables("*")},
		"POST /_bulk\n{\"drop\":{\"_index\":\"a\"}}\n":                                         {"opaque,write", tables("*"), tables("*")},
		"POST /a/_bulk\n{\"delete\":{\"_index\":1}}\n":                                         {"opaque,write", tables("a"), tables("a")},
		"POST /_msearch\n{\"index\":\"a\"}\n":                                                  {"opaque,read", tables("*", "a"), nil},
		"POST /_msearch\n{\"index\":\"a\"}\n{\"query\":{\"script\":{}}}\n":                     {"opaque,read", tables("a"), nil},
		`GET /_mget {"docs":[{"_index":1}]}`:                                                   {"opaque,read", tables("*"), nil},
		// duplicate names at any depth and invalid UTF-8 (Ruling T5-a)
		`POST /logs/_search {"size":1,"size":2}`:                                 {"opaque,read", tables("logs"), nil},
		`POST /logs/_search {"query":{"a":{"script":{}},"a":{}}}`:                {"opaque,read", tables("logs"), nil},
		"POST /_bulk\n{\"delete\":{\"_index\":\"a\",\"_index\":\"secret-1\"}}\n": {"opaque,write", tables("*"), tables("*")},
		"POST /x/_msearch\n{\"index\":\"a\",\"index\":\"b\"}\n{}\n":              {"opaque,read", tables("x"), nil},
		"POST /logs/_search {\"q\":\"\xff\"}":                                    {"opaque,read", tables("logs"), nil},
		// non-array docs, ids, actions and non-object entries
		`GET /a/_mget {"docs":{"_index":"b"}}`:                      {"opaque,read", tables("a", "b"), nil},
		`GET /a/_mget {"ids":"1"}`:                                  {"opaque,read", tables("a"), nil},
		`GET /a/_mget {"docs":["b"]}`:                               {"opaque,read", tables("a"), nil},
		`POST /_aliases {"actions":{"remove_index":{"index":"a"}}}`: {"opaque,write", tables("*", "a"), tables("*")},
		`POST /_aliases {"actions":["a"]}`:                          {"opaque,write", tables("*"), tables("*")},
		`POST /_aliases {"actions":[{"remove_index":"a"}]}`:         {"destructive,opaque,write", tables("*"), tables("*")},
		// _msearch header keys are an allowlist (MultiSearchRequest)
		"POST /x/_msearch\n{\"indices\":[\"a\"],\"routing\":\"r\"}\n{}\n": {"read", tables("a", "x"), nil},
		"POST /x/_msearch\n{\"index\":\"a\",\"pipeline\":\"p\"}\n{}\n":    {"opaque,read", tables("x"), nil},
		// index references inside bodies at any depth
		`POST /logs/_search {"query":{"terms":{"user":{"index":"users","id":"1","path":"u"}}}}`:                                 {"read", tables("logs", "users"), nil},
		`POST /logs/_search {"query":{"more_like_this":{"like":[{"_index":"b","_id":"1"}]}}}`:                                   {"read", tables("b", "logs"), nil},
		`POST /logs/_search {"runtime_mappings":{"f":{"type":"lookup","target_index":"c"}}}`:                                    {"read", tables("c", "logs"), nil},
		`POST /logs/_search {"query":{"terms":{"user":{"index":5}}}}`:                                                           {"opaque,read", tables("logs"), nil},
		`PUT /logs {"settings":{"index":{"number_of_shards":1}},"mappings":{"properties":{"f":{"type":"text","index":false}}}}`: {"write", tables("logs"), tables("logs")},
	})
}

// TestClassifyESPathEncoding: the path is judged segment by segment after
// unescaping; a segment that decodes to "/" or an empty segment is opaque.
func TestClassifyESPathEncoding(t *testing.T) {
	check(t, map[string]want{
		"GET /%5Fsecurity/user":           {"privilege", nil, nil},
		"DELETE /%6Cogs":                  {"destructive", tables("logs"), tables("logs")},
		"GET /logs%2Csecret/_search":      {"read", tables("logs", "secret"), nil},
		"GET /a%2Fb/_search":              {"opaque", nil, nil},
		"GET /logs//_search":              {"opaque", nil, nil},
		"GET /logs/_search/":              {"read", tables("logs"), nil},
		"GET /%zz/_search":                {"opaque", nil, nil},
		"GET /logs/../secret/_search":     {"opaque", nil, nil},
		"GET /logs/%2E%2E/secret/_search": {"opaque", nil, nil},
		"GET /./_search":                  {"opaque", nil, nil},
		"GET /%2e/_search":                {"opaque", nil, nil},
	})
}

// TestESAllIndices: expressions that are not a concrete index name and the
// document reads without an index report the table "*" (Rulings C16, G15).
func TestESAllIndices(t *testing.T) {
	star := tables("*")
	check(t, map[string]want{
		"GET /_search":                      {"read", star, nil},
		"GET /_all/_search":                 {"read", star, nil},
		"GET /logs-*/_search":               {"read", star, nil},
		"GET /logs,-logs-1/_search":         {"read", tables("*", "logs"), nil},
		"GET /%3Clogs-%7Bnow%7D%3E/_search": {"read", star, nil},
		"GET /log%3F/_search":               {"read", star, nil},
		"GET /log%5Ba%5D/_search":           {"read", star, nil},
		"POST /_count":                      {"read", star, nil},
		"POST /_field_caps":                 {"read", star, nil},
		"POST /_async_search":               {"read", star, nil},
		"POST /_knn_search":                 {"read", star, nil},
		"POST /_terms_enum":                 {"read", star, nil},
		"POST /_eql/search":                 {"read", star, nil},
		"POST /_sql/translate":              {"read", star, nil},
		"POST /_query/async":                {"read", star, nil},
		"POST /_msearch\n{}\n{}\n":          {"read", star, nil},
		`GET /_mget {"docs":[{"_id":"1"}]}`: {"read", star, nil},
		`GET /_mget {"ids":["1"]}`:          {"read", star, nil},
		"DELETE /_all":                      {"destructive", star, star},
		"DELETE /*":                         {"destructive", star, star},
		"GET /_all,logs/_search":            {"read", tables("*", "logs"), nil},
		"GET /_x,logs/_search":              {"read", tables("*", "logs"), nil},
		"GET /_*/_search":                   {"read", star, nil},
		"GET /remote:secret-1/_search":      {"read", star, nil},
		"GET /secret-1::failures/_search":   {"read", star, nil},
		// reads of document data whose source is not named (Ruling T5-b)
		"GET /_cat/count":                                 {"read", star, nil},
		"GET /_cat/count/secret-1":                        {"read", star, nil},
		"GET /_cat/indices":                               {"read", nil, nil},
		"GET /_application/search_application/a/_search":  {"read", star, nil},
		"POST /_application/search_application/a/_search": {"opaque", star, nil},
		"GET /_ml/datafeeds/d/_preview":                   {"read", star, nil},
		"GET /_transform/t/_preview":                      {"read", star, nil},
		"POST /_transform/_preview":                       {"opaque", star, nil},
		`POST /_query {"query":"FROM secret-1"}`:          {"read", star, nil},
	})
}

// TestESWildcardTouchesSecrets: with secret_tables set, "*" is secrets
// through sqlclass.Classify, the path the server's TestCommand takes; the
// gateway Guard marks secrets with the same sqlclass.SecretTable.
func TestESWildcardTouchesSecrets(t *testing.T) {
	opt := sqlclass.Options{SecretTables: []string{"secret-*"}}
	for _, text := range []string{"GET /secret-1/_search", "GET /_search", "GET /logs-*/_search", "GET /_all/_search", "POST /_sql", "POST /_query",
		"GET /_all,logs/_search", "GET /remote:secret-1/_search", "GET /secret-1::failures/_search", "GET /_cat/count/secret-1",
		"POST /x/_msearch\n{\"indices\":\"secret-1\"}\n{}\n",
		`POST /logs/_search {"query":{"terms":{"u":{"index":"secret-1","id":"1","path":"u"}}}}`,
		`POST /logs/_search {"query":{"more_like_this":{"like":[{"_index":"secret-1","_id":"1"}]}}}`,
		`POST /logs/_search {"runtime_mappings":{"f":{"type":"lookup","target_index":"secret-1"}}}`} {
		r := sqlclass.Classify(Dialect, text, opt)
		assert.Contains(t, r.Classes, shellclass.Secrets, text)
	}
	r := sqlclass.Classify(Dialect, "GET /logs/_search", opt)
	assert.Equal(t, []shellclass.Class{shellclass.Read}, r.Classes)
	r = sqlclass.Classify(Dialect, "GET /_search", sqlclass.Options{})
	assert.Equal(t, []shellclass.Class{shellclass.Read}, r.Classes, "no secret tables: * is not secrets")
}

func BenchmarkClassifyES(b *testing.B) {
	body := `{"query":{"bool":{"must":[{"match":{"message":"error"}},{"range":{"@timestamp":{"gte":"now-1h"}}}],` +
		`"filter":[{"term":{"service.name":"api"}}]}},"size":50,"sort":[{"@timestamp":"desc"}],` +
		`"_source":["message","@timestamp","service.name","host.name"],"aggs":{"by_host":{"terms":{"field":"host.name","size":10}}}}`
	text := FormatRequest("POST", "/logs/_search", []byte(body))
	var c Classifier
	b.ReportAllocs()
	for b.Loop() {
		c.Classify(text, sqlclass.Options{})
	}
}

// TestAPI: the API of a request URI is the one Classify reads, whatever
// the query; an unreadable path is not ok.
func TestAPI(t *testing.T) {
	for uri, want := range map[string]string{
		"/_bulk": "_bulk", "/logs/_bulk?refresh=true": "_bulk", "/_all/_bulk": "_bulk", "/a,b/_bulk": "_bulk",
		"/_security/user/bob?a=%zz": "_security", "/%5Fsecurity/user/bob": "_security", "/logs-*/_search": "_search",
		"/logs": "", "/": "", "/logs/_doc/1": "_doc",
	} {
		api, ok := API(uri)
		assert.True(t, ok, uri)
		assert.Equal(t, want, api, uri)
	}
	for _, uri := range []string{"/_security//user", "/_security/%2F/x", "/./_bulk", "/%zz"} {
		_, ok := API(uri)
		assert.False(t, ok, uri)
	}
}
