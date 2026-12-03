package mongoconnector

import (
	"path"
	"slices"
	"strings"

	"github.com/werbot/werbot/internal/connector/mongodb"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// Refusals of a command whose databases the gateway cannot check against
// allowed_databases: the classifier does not know it, or its tables are
// incomplete (opaque).
const (
	errUnknownCommand = "werbot: query denied: database check unavailable: unknown command "
	errOpaqueCommand  = "werbot: query denied: database check unavailable: opaque command "
)

// databases checks the databases op names against allowed_databases (none
// set: any) and returns the client's text of a refusal. The command's $db
// and the database of every table must be allowed; admin is exempt for a
// read-only command without a collection and for bulkWrite, whose nsInfo
// namespaces are its tables (Ruling G12). It classifies through the
// Guard's shared cache only when allowed_databases is set (Ruling G27).
func (c *session) databases(op dbproxy.Op, name string) string {
	allowed := c.cfg.GetAllowedDatabases()
	switch {
	case len(allowed) == 0:
		return ""
	case !mongodb.Known(name):
		return errUnknownCommand + name
	case op.Opaque:
		return errOpaqueCommand + name
	}
	r := c.g.Classify(op.Text)
	if slices.Contains(r.Classes, shellclass.Opaque) {
		return errOpaqueCommand + name
	}
	if !adminExempt(op.DB, name, r) && !allowedName(op.DB, allowed) {
		return notAllowed(op.DB)
	}
	for _, t := range slices.Concat(r.Tables, r.WriteTables) {
		if db, _, _ := strings.Cut(t, "."); !allowedName(db, allowed) {
			return notAllowed(db)
		}
	}
	return ""
}

func notAllowed(db string) string { return "werbot: database " + db + " is not allowed" }

// adminExempt reports a command in admin that names no database of its own
// there: a read without tables, or bulkWrite.
func adminExempt(db, name string, r sqlclass.Result) bool {
	return db == "admin" && (name == "bulkWrite" ||
		len(r.Tables) == 0 && slices.Equal(r.Classes, []shellclass.Class{shellclass.Read}))
}

// allowedName reports whether a glob of allowed matches database db.
func allowedName(db string, allowed []string) bool {
	return slices.ContainsFunc(allowed, func(g string) bool { ok, _ := path.Match(g, db); return ok })
}
