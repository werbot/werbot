package elasticsearch

import (
	"net/url"
	"slices"
	"strings"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// Dialect is the sqlclass dialect of the request texts of the type.
const Dialect sqlclass.Dialect = TypeName

func init() { sqlclass.Register(Dialect, Classifier{}) }

// Classifier classifies request texts (FormatRequest) by method and path,
// then by body. It never reads Options.SecretTables: an index expression
// that is not a concrete name, and a document read without an index, report
// the table "*", which sqlclass.SecretTable treats as secret whenever secret
// table globs are set (Ruling C16), on the gateway and in TestCommand alike.
type Classifier struct{}

// star is the table of all indices.
var star = []string{"*"}

// adminAPIs are the privilege APIs: true for any method, false for any
// method but GET.
var adminAPIs = map[string]bool{
	"_security": true, "_snapshot": true, "_ilm": true,
	"_cluster": false, "_nodes": false, "_scripts": false,
}

// readAPIs are read with GET, POST or DELETE.
var readAPIs = set("_search", "_count", "_mget", "_msearch", "_query", "_sql", "_field_caps", "_validate",
	"_explain", "_pit", "_termvectors", "_mtermvectors", "_async_search", "_knn_search", "_terms_enum", "_eql")

// writeAPIs are write with PUT, POST or DELETE.
var writeAPIs = set("_doc", "_create", "_update", "_bulk", "_update_by_query", "_mapping", "_settings",
	"_alias", "_aliases", "_open", "_close", "_refresh", "_flush", "_forcemerge")

// metadataAPIs return cluster or index metadata, never document data:
// their reads without an index name no table. Any other read without an
// index reads documents it cannot name, which is the table "*" (Rulings
// G15, T5-b).
var metadataAPIs = set("_cat", "_cluster", "_nodes", "_tasks", "_stats", "_alias", "_aliases", "_mapping",
	"_settings", "_resolve", "_ingest", "_scripts", "_template", "_index_template", "_component_template",
	"_data_stream", "_license", "_xpack", "_features", "_health_report", "_remote", "_segments", "_recovery",
	"_shard_stores", "_analyze", "_security", "_snapshot", "_ilm", "_slm")

func set(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// Classify classifies one request text; a text that is not a request or a
// path it cannot read is [opaque].
func (Classifier) Classify(text string, _ sqlclass.Options) sqlclass.Result {
	method, uri, body, err := SplitRequest(text)
	if err != nil {
		return sqlclass.Opaque()
	}
	t, ok := parseTarget(uri)
	if !ok {
		return sqlclass.Opaque()
	}
	class := classOf(method, t)
	a := acc{classes: []shellclass.Class{class}, writing: class == shellclass.Write || class == shellclass.Destructive}
	def := defaults(class, t)
	a.touch(t.index)
	if !a.body(t, def, []byte(body)) {
		a.add(shellclass.Opaque)
		a.touch(def)
	}
	if len(a.tables) == 0 {
		a.touch(def)
	}
	if t.source {
		a.add(shellclass.Opaque)
	}
	return a.result()
}

// API is the API a request URI calls as Classify reads its path: the
// first segment after the index expression (_bulk, _security, …; "" for
// an index or the root). ok is false for a path Classify cannot read,
// which is [opaque]. The query is not read.
func API(requestURI string) (api string, ok bool) {
	p, _, _ := strings.Cut(requestURI, "?")
	t, ok := parseTarget(p)
	return t.seg(0), ok
}

// target is the path and query of a request.
type target struct {
	index  []string // the names of the index expression of the path; nil without one
	api    []string // the segments after the index expression
	source bool     // the query has a source parameter (a body Classify does not read)
}

// seg is segment i of the API, "" past its end.
func (t target) seg(i int) string {
	if i < len(t.api) {
		return t.api[i]
	}
	return ""
}

// parseTarget splits uri into unescaped path segments (Ruling G14): a
// segment that is empty, "." or ".." or decodes to "/" fails, as does an
// invalid query. A first segment is the index expression unless it is an
// API: a leading "_" and none of _all, a list, a pattern, date math or a
// cluster or selector separator.
func parseTarget(uri string) (t target, ok bool) {
	p, q, _ := strings.Cut(uri, "?")
	query, err := url.ParseQuery(q)
	if err != nil {
		return t, false
	}
	_, t.source = query["source"]
	p = strings.TrimSuffix(strings.TrimPrefix(p, "/"), "/")
	if p == "" {
		return t, true
	}
	for s := range strings.SplitSeq(p, "/") {
		seg, ok := segment(s)
		if !ok {
			return target{}, false
		}
		t.api = append(t.api, seg)
	}
	if first := t.api[0]; indexExpr(first) {
		t.index, t.api = names(first), t.api[1:]
	}
	return t, true
}

// segment is one path segment unescaped; empty, ".", ".." and a decoded
// "/" fail.
func segment(s string) (string, bool) {
	seg, err := url.PathUnescape(s)
	return seg, err == nil && seg != "" && seg != "." && seg != ".." && !strings.Contains(seg, "/")
}

// indexExpr reports whether a first path segment is an index expression,
// not an API.
func indexExpr(first string) bool {
	return !strings.HasPrefix(first, "_") || first == "_all" || strings.ContainsAny(first, ",*?[<:")
}

// names are the index names of a comma-separated expression; a name that
// is not concrete is "*".
func names(expr string) []string {
	out := strings.Split(expr, ",")
	for i, n := range out {
		if !concrete(n) {
			out[i] = "*"
		}
	}
	return out
}

// concrete reports whether n names one local index as secret table globs
// see it: not empty, no leading "_" (_all), no wildcards, not date math
// (<…>), not an exclusion (-…), no remote cluster or selector (":").
func concrete(n string) bool {
	return n != "" && !strings.ContainsAny(n, "*?[:") && !strings.HasPrefix(n, "_") &&
		!strings.HasPrefix(n, "<") && !strings.HasPrefix(n, "-")
}

// classOf is the base class of a request by method and path; the first
// matching rule wins.
func classOf(method string, t target) shellclass.Class {
	api := t.seg(0)
	switch {
	case admin(method, t):
		return shellclass.Privilege
	case templated(t):
		return shellclass.Opaque
	case destroys(method, t):
		return shellclass.Destructive
	case readAPIs[api] && slices.Contains([]string{"GET", "POST", "DELETE"}, method):
		return shellclass.Read
	case writes(method, t):
		return shellclass.Write
	case method == "GET" || method == "HEAD":
		return shellclass.Read
	}
	return shellclass.Opaque
}

// admin reports whether the request is privilege.
func admin(method string, t target) bool {
	anyMethod, ok := adminAPIs[t.seg(0)]
	switch {
	case ok:
		return anyMethod || method != "GET"
	case t.seg(0) == "_tasks":
		return method == "POST" && slices.Contains(t.api, "_cancel")
	}
	return false
}

// templated reports whether the request runs a search template.
func templated(t target) bool {
	return t.seg(1) == "template" && slices.Contains([]string{"_search", "_msearch", "_render"}, t.seg(0))
}

// destroys reports whether the request deletes: _delete_by_query, or DELETE
// of an index.
func destroys(method string, t target) bool {
	return t.seg(0) == "_delete_by_query" || method == "DELETE" && indexRoot(t)
}

// writes reports whether the request writes: POST _reindex, a write API
// with PUT, POST or DELETE, or PUT of an index.
func writes(method string, t target) bool {
	return t.seg(0) == "_reindex" && method == "POST" ||
		writeAPIs[t.seg(0)] && slices.Contains([]string{"PUT", "POST", "DELETE"}, method) ||
		method == "PUT" && indexRoot(t)
}

// indexRoot reports whether the path is an index expression alone.
func indexRoot(t target) bool { return t.index != nil && len(t.api) == 0 }

// defaults is the index expression a request acts on when neither its path
// nor its body names one: the path's; none for privilege and for metadata
// reads; else "*": document reads, writes and unknown requests without an
// index may touch any index (Rulings G15, T5-b).
func defaults(class shellclass.Class, t target) []string {
	switch {
	case t.index != nil, class == shellclass.Privilege, class == shellclass.Read && metadata(t):
		return t.index
	}
	return star
}

// metadata reports whether an index-less read returns no document data:
// the root, a metadata API (_cat except count), or a scroll continuation.
func metadata(t target) bool {
	api := t.seg(0)
	return len(t.api) == 0 || metadataAPIs[api] && (api != "_cat" || t.seg(1) != "count") ||
		api == "_search" && t.seg(1) == "scroll"
}

// acc collects the classes and tables of one request.
type acc struct {
	classes        []shellclass.Class
	tables, writes []string
	refs           []string // indices a body references (terms lookups, …); never a default
	writing        bool     // the base class writes: touched indices are write tables too
}

func (a *acc) add(c shellclass.Class) { a.classes = append(a.classes, c) }

func (a *acc) read(names []string) { a.tables = append(a.tables, names...) }

func (a *acc) write(names []string) {
	a.tables = append(a.tables, names...)
	a.writes = append(a.writes, names...)
}

// touch records indices the request acts on with its base class.
func (a *acc) touch(names []string) {
	if a.writing {
		a.write(names)
		return
	}
	a.read(names)
}

func (a *acc) result() sqlclass.Result {
	return sqlclass.Result{Classes: sqlclass.Merge(a.classes, nil), Tables: sqlclass.SortedUnique(append(a.tables, a.refs...)),
		WriteTables: sqlclass.SortedUnique(a.writes), Statements: 1}
}
