package mongodb

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// errOneDocument is a command text that is not exactly one JSON document.
var errOneDocument = errors.New("mongodb: command text must be one JSON document")

// Dialect is the sqlclass dialect of MongoDB command texts (CommandText).
const Dialect sqlclass.Dialect = TypeName

func init() { sqlclass.Register(Dialect, Classifier{}) }

// Classifier is the sqlclass parser of the MongoDB dialect.
type Classifier struct{}

// Classify classifies a command text (one relaxed Extended JSON document, as
// CommandText writes it) by its first key, the command name. A text that is
// not exactly one valid UTF-8 JSON document, an unknown command and an
// explain of an unknown command are opaque. A known command adds opaque for
// JavaScript (a code value, $where, $function, $accumulator) at any depth,
// a key twice in one document, and a namespace or stage it cannot read.
// Tables are "<db>.<collection>" (database-level commands "<db>"); the
// collections system.users and system.roles are secrets. Secret table globs
// are applied by sqlclass.Classify.
func (Classifier) Classify(text string, _ sqlclass.Options) sqlclass.Result {
	raw, err := ParseText(text)
	if err != nil {
		return sqlclass.Opaque()
	}
	doc := bsoncore.Document(raw)
	c := classification{db: stringField(doc, "$db")}
	if !c.command(doc, false) {
		return sqlclass.Opaque()
	}
	if suspicious(doc, true) {
		c.opaque()
	}
	return c.result()
}

// ParseText reads text as exactly one Extended JSON document, the way the
// classifier reads a command text: the ExtJSON parser ignores bytes after
// the document and replaces invalid UTF-8, so both are checked first.
func ParseText(text string) (bson.Raw, error) {
	b := []byte(text)
	switch {
	case !utf8.Valid(b):
		return nil, errUTF8
	case !json.Valid(b):
		return nil, errOneDocument
	}
	var raw bson.Raw
	if err := bson.UnmarshalExtJSON(b, false, &raw); err != nil {
		return nil, fmt.Errorf("mongodb: %w", err)
	}
	return raw, nil
}

// classification collects the classes and tables of one command.
type classification struct {
	db             string // $db of the command; "" when missing or not a string
	dbLevel        bool   // aggregate: 1 (a database-level pipeline)
	classes        []shellclass.Class
	tables, writes []string
}

func (c *classification) add(cl shellclass.Class) { c.classes = append(c.classes, cl) }
func (c *classification) opaque()                 { c.add(shellclass.Opaque) }

// result is the sqlclass result: classes ascending, read dropped next to
// write, destructive or privilege, write dropped next to destructive.
func (c *classification) result() sqlclass.Result {
	cl := sqlclass.Merge(c.classes, nil)
	has := func(x shellclass.Class) bool { return slices.Contains(cl, x) }
	cl = slices.DeleteFunc(cl, func(x shellclass.Class) bool {
		return x == shellclass.Read && (has(shellclass.Write) || has(shellclass.Destructive) || has(shellclass.Privilege)) ||
			x == shellclass.Write && has(shellclass.Destructive)
	})
	return sqlclass.Result{
		Classes: cl, Tables: sqlclass.SortedUnique(c.tables), WriteTables: sqlclass.SortedUnique(c.writes), Statements: 1,
	}
}

// collection adds the collection named by the string v in $db.
func (c *classification) collection(v bsoncore.Value, write bool) {
	coll, ok := v.StringValueOK()
	if !ok {
		c.opaque()
		return
	}
	c.namespace(c.db, coll, write)
}

// fullNamespace adds the namespace "<db>.<collection>" of the string v.
func (c *classification) fullNamespace(v bsoncore.Value, write bool) {
	ns, ok := v.StringValueOK()
	db, coll, found := strings.Cut(ns, ".")
	if !ok || !found {
		c.opaque()
		return
	}
	c.namespace(db, coll, write)
}

// namespace adds the table db.coll; a name path.Match cannot match safely
// is opaque instead.
func (c *classification) namespace(db, coll string, write bool) {
	if !validDB(db) || coll == "" || strings.ContainsAny(coll, "/\x00") {
		c.opaque()
		return
	}
	c.table(db+"."+coll, write)
	if coll == "system.users" || coll == "system.roles" {
		c.add(shellclass.Secrets)
	}
}

// database adds $db as the table of a database-level command.
func (c *classification) database(write bool) {
	if !validDB(c.db) {
		c.opaque()
		return
	}
	c.table(c.db, write)
}

func (c *classification) table(t string, write bool) {
	c.tables = append(c.tables, t)
	if write {
		c.writes = append(c.writes, t)
	}
}

// validDB reports whether db is a database name that cannot alter how a
// namespace splits or matches.
func validDB(db string) bool {
	return db != "" && !strings.ContainsAny(db, "./\x00")
}

// field is the value of key in d, the zero Value (Type 0) when missing.
func field(d bsoncore.Document, key string) bsoncore.Value {
	v, err := d.LookupErr(key)
	if err != nil {
		return bsoncore.Value{}
	}
	return v
}

func stringField(d bsoncore.Document, key string) string {
	s, _ := field(d, key).StringValueOK()
	return s
}

// documents calls f for each document of the array v; a missing v is
// nothing, anything else that is not an array of documents is opaque.
func (c *classification) documents(v bsoncore.Value, f func(bsoncore.Document)) {
	if v.Type == 0 {
		return
	}
	arr, ok := v.ArrayOK()
	if !ok {
		c.opaque()
		return
	}
	values, err := arr.Values()
	if err != nil {
		c.opaque()
		return
	}
	for _, x := range values {
		if d, ok := x.DocumentOK(); ok {
			f(d)
		} else {
			c.opaque()
		}
	}
}

// suspicious reports whether the document (or array) d holds JavaScript
// (a code value or a $where, $function or $accumulator key) or a key twice
// in one document, at any depth. The ExtJSON parser bounds the depth.
func suspicious(d []byte, doc bool) bool {
	var buf [16]string
	keys := buf[:0]
	for rest := d[4 : len(d)-1]; len(rest) > 0; {
		e, r, ok := bsoncore.ReadElement(rest)
		if !ok || doc && jsKey(e.Key()) || suspiciousValue(e.Value()) {
			return true
		}
		if doc {
			keys = append(keys, e.Key())
		}
		rest = r
	}
	slices.Sort(keys)
	return len(slices.Compact(keys)) != len(keys)
}

func suspiciousValue(v bsoncore.Value) bool {
	switch v.Type {
	case bsoncore.TypeJavaScript, bsoncore.TypeCodeWithScope:
		return true
	case bsoncore.TypeEmbeddedDocument:
		return suspicious(v.Data, true)
	case bsoncore.TypeArray:
		return suspicious(v.Data, false)
	}
	return false
}

func jsKey(k string) bool {
	return k == "$where" || k == "$function" || k == "$accumulator"
}
