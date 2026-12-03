package mysqlconnector

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// Refusals of a text whose databases the gateway cannot check against
// allowed_databases.
const (
	errUnsafeLexing = "werbot: database check unavailable: unsupported sql_mode or character set" // Ruling O1
	errOpaqueText   = "werbot: database check unavailable: opaque query"
	errUnknownDB    = "werbot: database check unavailable: session database unknown"
)

// quoteIdent is s as a backticked identifier (Ruling G20).
func quoteIdent(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

// use decides a change of the session database to db by name (the
// handshake, COM_INIT_DB): allowed_databases, then the Guard on
// "USE `<db>`" (Ruling C7). It returns the op, its verdict and the client
// text of a refusal.
func (c *session) use(ctx context.Context, db string) (dbproxy.Op, dbproxy.Verdict, string, error) {
	op := dbproxy.Op{Kind: "query", Text: "USE " + quoteIdent(db), DB: c.dbName}
	if !allowedName(db, c.cfg.GetAllowedDatabases()) {
		return op, dbproxy.Verdict{}, "werbot: database " + db + " is not allowed", nil
	}
	v, err := c.check(ctx, &op)
	if err != nil || v.Allow {
		return op, v, "", err
	}
	return op, v, dbproxy.DeniedText(v), nil
}

// handshakeDB decides the database the client's login names (or the
// resource's): a refusal is logged and ends the login.
func (c *session) handshakeDB(ctx context.Context, db string) error {
	start := time.Now()
	op, v, refusal, err := c.use(ctx, db)
	if err != nil || refusal == "" {
		return err
	}
	e := c.entry("command", op, v, start)
	e.Decision, e.Error = "deny", errText(mysql.ER_SPECIFIC_ACCESS_DENIED_ERROR, "42000", refusal)
	c.g.Log(e)
	return errors.New(refusal)
}

// textScan is what the database check learned of a text.
type textScan struct {
	use    bool // the text may change the session database
	opaque bool // the classifier did not understand the text
}

// useWords are the words a text that changes the session database holds,
// in any case: USE itself, or EXECUTE of dynamic SQL, where MariaDB runs a
// USE the classifier cannot see (Ruling T10-c).
var useWords = []string{"use", "execute"}

// databases checks the databases a text names against allowed_databases
// and tells whether running the text can change the session database. It
// classifies only when allowed_databases is set or the text holds a
// useWords word: a USE cannot be spelled without one. It returns the
// client text of a refusal.
func (c *session) databases(text string) (textScan, string) {
	allowed := c.cfg.GetAllowedDatabases()
	mayUse := slices.ContainsFunc(useWords, func(w string) bool { return containsFold(text, w) })
	if len(allowed) == 0 && !mayUse {
		return textScan{}, ""
	}
	switch {
	case len(allowed) == 0:
	case c.unsafe:
		return textScan{}, errUnsafeLexing
	case c.dbUnknown:
		return textScan{}, errUnknownDB
	}
	res := c.g.Classify(text)
	sc := textScan{opaque: slices.Contains(res.Classes, shellclass.Opaque)}
	sc.use = mayUse && (c.unsafe || sc.opaque || slices.ContainsFunc(res.Tables, func(t string) bool { return strings.HasSuffix(t, ".*") })) // "<db>.*": USE, SHOW TABLES FROM
	return sc, c.allowedText(res, sc.opaque, allowed)
}

// allowedText is the refusal of a text of classification res, empty when
// allowed_databases admits every database it names. An opaque text names
// databases the classifier did not see: it is refused.
func (c *session) allowedText(res sqlclass.Result, opaque bool, allowed []string) string {
	if len(allowed) == 0 {
		return ""
	}
	if opaque {
		return errOpaqueText
	}
	if db, ok := allowedDB(res, c.dbName, allowed); !ok {
		return "werbot: database " + db + " is not allowed"
	}
	return ""
}

// allowedDB reports whether allowed_databases (empty admits any) admit
// every database the tables of res name; db is the first one they do not.
// A table without a database is in cur. A name with several dots is
// ambiguous (a database or table name may hold a dot): every database it
// may name must be allowed. information_schema is always open.
func allowedDB(res sqlclass.Result, cur string, allowed []string) (db string, ok bool) {
	if len(allowed) == 0 {
		return "", true
	}
	for _, tables := range [...][]string{res.Tables, res.WriteTables} {
		for _, t := range tables {
			if db, ok := allowedTable(t, cur, allowed); !ok {
				return db, false
			}
		}
	}
	return "", true
}

// allowedTable checks the databases table t names, cur when none.
func allowedTable(t, cur string, allowed []string) (db string, ok bool) {
	dot := false
	for i := range len(t) {
		if t[i] == '.' {
			dot = true
			if !allowedName(t[:i], allowed) {
				return t[:i], false
			}
		}
	}
	if !dot && !allowedName(cur, allowed) {
		return cur, false
	}
	return "", true
}

// allowedName reports whether allowed_databases admit database db; no
// database (empty) is no database to check.
func allowedName(db string, allowed []string) bool {
	return len(allowed) == 0 || db == "" || strings.EqualFold(db, "information_schema") ||
		slices.ContainsFunc(allowed, func(g string) bool { ok, _ := path.Match(g, db); return ok })
}

// containsFold reports whether s holds the lower-case ASCII word w in any
// case, without allocating.
func containsFold(s, w string) bool {
	for i := 0; i+len(w) <= len(s); i++ {
		j := 0
		for j < len(w) && lower(s[i+j]) == w[j] {
			j++
		}
		if j == len(w) {
			return true
		}
	}
	return false
}

func lower(b byte) byte {
	if 'A' <= b && b <= 'Z' {
		return b + 'a' - 'A'
	}
	return b
}
