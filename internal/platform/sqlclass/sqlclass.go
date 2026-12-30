// Package sqlclass sorts a query text into the risk classes of shellclass
// and lists the tables it reads and writes. Each dialect registers its
// Parser; Classify wraps it with fail-closed bounds: any failure is opaque.
package sqlclass

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/werbot/werbot/internal/platform/shellclass"
)

// Dialect names a query language; it equals the connector type name.
type Dialect string

// Dialects.
const (
	Postgres Dialect = "postgres"
	MySQL    Dialect = "mysql"
)

// MaxText is the longest text Classify passes to a parser.
const MaxText = 1 << 20

const (
	maxGlobs   = 64
	maxGlobLen = 255
)

// maxSecretWork bounds the comparisons of one request with the secret table
// globs: path.Match compares up to every byte of a name with every byte of a
// glob. That much takes about 0.1 s; an ordinary request is far below it.
const maxSecretWork = 32_000_000

// Options tune one classification.
type Options struct {
	SecretTables []string // globs over "schema.table" (path.Match)
	Preset       string   // application preset of a "site" resource, "" is none

	// Person is whose text it is: the costly texts of one person wait for each
	// other as long as another person waits.
	Person string
	// Context ends the wait and the parse of a costly text, whose result is
	// transient then; nil: nothing does.
	Context context.Context
}

// Result is the classification of one text. Classes are ascending and never
// empty; Tables and WriteTables are ascending without duplicates. Callers
// must not modify the slices (results are cached and shared).
type Result struct {
	Classes             []shellclass.Class
	Tables, WriteTables []string
	Statements          int
	// Transient marks an opaque result that may change on retry (parser busy,
	// not ready or broken, panic, text too long, no parser). It is never cached.
	Transient bool
}

// Parser classifies texts of one dialect. It is safe for concurrent use.
// A parser reports a busy, not-ready or broken state as a Transient result;
// Classify turns that into a transient [opaque].
type Parser interface {
	Classify(sql string, opt Options) Result
}

// ProtectedParams are the session settings whose change is privilege. The
// lexing settings keep the server's statement boundaries equal to the parser's.
var ProtectedParams = []string{
	"statement_timeout", "default_transaction_read_only", "transaction_read_only",
	"role", "session_authorization", "search_path",
	"standard_conforming_strings", "client_encoding", "backslash_quote",
	// mysql
	"max_execution_time", "sql_safe_updates", "transaction_isolation",
	"tx_read_only", "tx_isolation", "max_statement_time", "sql_log_bin",
}

// parsers is filled by Register from package init functions only, so reads
// need no lock.
var parsers = map[Dialect]Parser{}

// Register installs the parser of d. A second parser for d panics.
func Register(d Dialect, p Parser) {
	if _, ok := parsers[d]; ok {
		panic(fmt.Sprintf("sqlclass: dialect %q registered twice", d))
	}
	parsers[d] = p
}

// Classify classifies sql with the parser of d, then marks secret tables.
// A missing parser, a text over MaxText, a panic or a transient parser result
// give a transient [opaque]; a result without classes gives [opaque].
func Classify(d Dialect, sql string, opt Options) (r Result) {
	p, ok := parsers[d]
	if !ok || len(sql) > MaxText {
		return Transient()
	}
	defer func() {
		if recover() != nil {
			r = Transient()
		}
	}()
	r = p.Classify(sql, opt)
	switch {
	case r.Transient:
		return Transient()
	case len(r.Classes) == 0:
		return Opaque()
	}
	return MarkSecrets(r, opt.SecretTables)
}

// Opaque is the deterministic fail-closed result.
func Opaque() Result {
	return Result{Classes: []shellclass.Class{shellclass.Opaque}}
}

// Transient is the fail-closed result of a failure that may pass on retry;
// it is never cached.
func Transient() Result {
	r := Opaque()
	r.Transient = true
	return r
}

// MarkSecrets adds secrets when a table of r matches one of globs. It returns
// a copy with new Classes and leaves r unchanged.
func MarkSecrets(r Result, globs []string) Result {
	if len(globs) == 0 || slices.Contains(r.Classes, shellclass.Secrets) {
		return r
	}
	if TouchesSecret(r.Tables, r.WriteTables, globs, "", nil) {
		r.Classes = Merge(r.Classes, []shellclass.Class{shellclass.Secrets})
	}
	return r
}

// TouchesSecret reports whether a request on tables and writes touches a table
// that matches one of globs. With a db each table is matched as it is and as
// qualify(db, table), its "<db>.<table>" name. A request with more names than
// maxSecretWork allows to match is taken as one that does.
func TouchesSecret(tables, writes, globs []string, db string, qualify func(db, table string) string) bool {
	if overSecretWork(tables, writes, globs, db) {
		return true
	}
	secret := func(t string) bool {
		return SecretTable(t, globs) || (db != "" && SecretTable(qualify(db, t), globs))
	}
	return slices.ContainsFunc(tables, secret) || slices.ContainsFunc(writes, secret)
}

// overSecretWork reports whether the bytes of all names, qualified ones too,
// times the bytes of all globs are above maxSecretWork.
func overSecretWork(tables, writes, globs []string, db string) bool {
	names := size(tables) + size(writes)
	if db != "" {
		names += names + int64(len(tables)+len(writes))*int64(len(db)+1)
	}
	return names*size(globs) > maxSecretWork
}

// size is the number of bytes of all texts.
func size(texts []string) (n int64) {
	for _, t := range texts {
		n += int64(len(t))
	}
	return n
}

// SecretTable reports whether table matches one of the secret table globs
// (path.Match); a bad glob never matches (ValidGlobs rejects it on save).
// The table "*" stands for all tables: secret whenever globs is not empty.
func SecretTable(table string, globs []string) bool {
	if table == "*" {
		return len(globs) > 0
	}
	for _, g := range globs {
		if ok, _ := path.Match(g, table); ok {
			return true
		}
	}
	return false
}

// Protected reports whether name is in ProtectedParams, ignoring case.
func Protected(name string) bool {
	return slices.ContainsFunc(ProtectedParams, func(p string) bool { return strings.EqualFold(p, name) })
}

// Merge returns the ascending union of a and b in a new slice.
func Merge(a, b []shellclass.Class) []shellclass.Class {
	out := slices.Concat(a, b)
	slices.Sort(out)
	return slices.Compact(out)
}

// SortedUnique sorts s in place and drops its duplicates; empty is nil.
func SortedUnique(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	slices.Sort(s)
	return slices.Compact(s)
}

// ValidGlobs checks secret table globs: at most 64, each at most 255
// characters and a valid path.Match pattern.
func ValidGlobs(globs []string) error {
	if len(globs) > maxGlobs {
		return fmt.Errorf("sqlclass: more than %d secret table globs", maxGlobs)
	}
	for _, g := range globs {
		if utf8.RuneCountInString(g) > maxGlobLen {
			return fmt.Errorf("sqlclass: secret table glob longer than %d characters", maxGlobLen)
		}
		if _, err := path.Match(g, ""); err != nil {
			return fmt.Errorf("sqlclass: secret table glob %q: %w", g, err)
		}
	}
	return nil
}
