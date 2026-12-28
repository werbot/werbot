package dbproxy

import (
	"container/list"
	"context"
	"crypto/sha256"
	"slices"
	"strings"
	"sync"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// Dialect classifies the operation texts of one resource type.
type Dialect interface {
	Classify(text string, opt sqlclass.Options) sqlclass.Result
}

type sqlDialect sqlclass.Dialect

func (d sqlDialect) Classify(text string, opt sqlclass.Options) sqlclass.Result {
	return sqlclass.Classify(sqlclass.Dialect(d), text, opt)
}

// SQLDialect is the Dialect of d through sqlclass.Classify.
func SQLDialect(d sqlclass.Dialect) Dialect { return sqlDialect(d) }

// classCacheSize is the number of texts one class cache keeps.
const classCacheSize = 4096

// classified is a classification with its Verdict and AccessRequest forms,
// computed once. Its slices are shared: nobody modifies them.
type classified struct {
	res                     sqlclass.Result
	classes, tables, writes []string
	key                     string // classes, tables and write tables: the decision cache key
}

func newClassified(r sqlclass.Result) *classified {
	c := &classified{res: r, tables: r.Tables, writes: r.WriteTables, classes: make([]string, len(r.Classes))}
	for i, cl := range r.Classes {
		c.classes[i] = string(cl)
	}
	c.key = strings.Join(c.classes, ",") + "\x00" + strings.Join(c.tables, ",") + "\x00" + strings.Join(c.writes, ",")
	return c
}

// opaque is the deterministic fail-closed classification.
var opaque = newClassified(sqlclass.Opaque())

// unclassified is of a line whose session ended before its text was
// classified: opaque for whoever looks for that, and why it is.
var unclassified = &classified{res: opaque.res, classes: append(slices.Clone(opaque.classes), "unclassified")}

// toolClassified is the classification of a tool call: the classes the
// connector gave the tool of its resource, never a shared cache's (one tool
// name may be classified differently on two resources); none is [opaque].
func toolClassified(classes []string) *classified {
	if len(classes) == 0 {
		return opaque
	}
	return &classified{classes: classes, key: strings.Join(classes, ",") + "\x00\x00"}
}

// classCache is an LRU of classifications by the SHA-256 of the text, shared
// by the sessions of one name (GuardConfig.Cache). Transient results never enter it.
type classCache struct {
	mu sync.Mutex
	ll list.List // of *cacheEntry, most recent first
	m  map[[32]byte]*list.Element
}

type cacheEntry struct {
	key [32]byte
	c   *classified
}

func (c *classCache) get(k [32]byte) *classified {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[k]
	if !ok {
		return nil
	}
	c.ll.MoveToFront(e)
	return e.Value.(*cacheEntry).c
}

func (c *classCache) put(k [32]byte, v *classified) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[k]; ok {
		e.Value.(*cacheEntry).c = v
		c.ll.MoveToFront(e)
		return
	}
	c.m[k] = c.ll.PushFront(&cacheEntry{key: k, c: v})
	if c.ll.Len() > classCacheSize {
		last := c.ll.Back()
		c.ll.Remove(last)
		delete(c.m, last.Value.(*cacheEntry).key)
	}
}

// classCaches holds the class caches of this gateway by name.
var classCaches = struct {
	sync.Mutex
	m map[string]*classCache
}{m: map[string]*classCache{}}

func classCacheOf(name string) *classCache {
	classCaches.Lock()
	defer classCaches.Unlock()
	c := classCaches.m[name]
	if c == nil {
		c = &classCache{m: map[[32]byte]*list.Element{}}
		classCaches.m[name] = c
	}
	return c
}

// classify is the classification of text (SHA-256 sha) run in database db
// with the session's secret tables. Secret tables are marked after the
// cache, which is shared.
func (g *Guard) classify(ctx context.Context, text string, sha [32]byte, db string) *classified {
	c := g.cached(ctx, text, sha)
	if len(g.secretTables) == 0 || slices.Contains(c.res.Classes, shellclass.Secrets) ||
		(!g.secret(c.tables, db) && !g.secret(c.writes, db)) {
		return c
	}
	r := c.res
	r.Classes = sqlclass.Merge(r.Classes, []shellclass.Class{shellclass.Secrets})
	return newClassified(r)
}

// cached is the classification of text (SHA-256 sha): from the shared
// cache, else from the dialect, cached unless transient; once the session's
// end has no time left for that (End), or when ctx ends first, unclassified. A
// Guard without a dialect (tool calls) has no texts to classify: opaque.
func (g *Guard) cached(ctx context.Context, text string, sha [32]byte) *classified {
	if g.dialect == nil {
		return opaque
	}
	if c := g.classes.get(sha); c != nil {
		g.hits.Inc()
		return c
	}
	if g.isLate() {
		return unclassified
	}
	c := newClassified(g.dialect.Classify(text, sqlclass.Options{Person: g.person, Context: ctx}))
	g.noteBroken()
	switch {
	case !c.res.Transient:
		g.classes.put(sha, c)
	case ctx.Err() != nil:
		return unclassified
	}
	return c
}

// secret reports whether one of tables matches a secret table glob. With
// QualifyTables a table is matched both as reported and as "<db>.<table>":
// a reported name joins schema and table with a dot, so a dotted name may
// be a table of db whose name holds a dot.
func (g *Guard) secret(tables []string, db string) bool {
	for _, t := range tables {
		if sqlclass.SecretTable(t, g.secretTables) ||
			(g.qualify && db != "" && sqlclass.SecretTable(g.names.name(db, t), g.secretTables)) {
			return true
		}
	}
	return false
}

// maxQualifiedNames bounds the qualified names one Guard keeps.
const maxQualifiedNames = 256

// qualifiedNames keeps the "<db>.<table>" names QualifyTables built, so a
// repeated table is not built again and Check does not allocate. Check and
// the querylog writer share it.
type qualifiedNames struct {
	mu sync.Mutex
	m  map[[2]string]string
}

func (q *qualifiedNames) name(db, table string) string {
	q.mu.Lock()
	defer q.mu.Unlock()
	k := [2]string{db, table}
	if n, ok := q.m[k]; ok {
		return n
	}
	if q.m == nil || len(q.m) >= maxQualifiedNames {
		q.m = map[[2]string]string{} // ponytail: dropped whole past the bound; an LRU if sessions touch more tables
	}
	n := db + "." + table
	q.m[k] = n
	return n
}

// noteBroken sets the parser gauge from the dialect's broken latch.
func (g *Guard) noteBroken() {
	if g.brokenFn == nil {
		return
	}
	var v int64
	if g.brokenFn() {
		v = 1
	}
	g.broken.Set(v)
}

// logClasses fills the classes and tables of a querylog entry of the fast
// path, which Check did not classify: from Full when set, else from Text.
func (g *Guard) logClasses(e *Entry) {
	text := e.Full
	if text == "" {
		text = e.Text
	}
	if e.Classes != nil || g.dialect == nil || text == "" || !slices.Contains(loggedKinds, e.Kind) {
		return
	}
	c, classify := unclassified, func() *classified { return g.classify(g.late, text, sha256.Sum256([]byte(text)), e.DB) }
	if len(text) < longText || g.isLate() { // late: known, or unclassified
		c = classify()
	} else {
		done := make(chan *classified, 1)
		go func() { done <- classify() }()
		select {
		case c = <-done:
		case <-g.late.Done(): // the parser cannot be stopped: it runs to its end alone
		}
	}
	e.Classes, e.Tables = c.classes, c.tables
}

// isLate reports whether the session's end has no time left to classify.
func (g *Guard) isLate() bool { return g.late.Err() != nil }

// loggedKinds are the querylog kinds the writer classifies.
var loggedKinds = []string{"query", "execute", "request", "command"}
