package mysql

import (
	"strings"
	"unicode"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// fallbackWords add classes to a text the parser rejects: statements it does
// not know (INSTALL PLUGIN, RESET, SET PERSIST, CHANGE MASTER, CREATE SERVER,
// ENGINE=CONNECT, …) and lexing settings with character sets it does not
// know. A word inside a literal or comment adds its class too: only stricter.
var fallbackWords = map[string]shellclass.Class{
	"INSTALL": shellclass.Privilege, "UNINSTALL": shellclass.Privilege, "RESET": shellclass.Privilege,
	"PURGE": shellclass.Privilege, "CLONE": shellclass.Privilege, "PERSIST": shellclass.Privilege,
	"PERSIST_ONLY": shellclass.Privilege, "REPLICA": shellclass.Privilege, "REPLICATION": shellclass.Privilege,
	"SLAVE": shellclass.Privilege, "MASTER": shellclass.Privilege, "SONAME": shellclass.Privilege,
	"NAMES": shellclass.Privilege, "CHARACTER": shellclass.Privilege, "CHARSET": shellclass.Privilege,
	"SQL_MODE": shellclass.Privilege, "CHARACTER_SET_CLIENT": shellclass.Privilege,

	"OUTFILE": shellclass.Egress, "DUMPFILE": shellclass.Egress, "SERVER": shellclass.Egress,
	"FEDERATED": shellclass.Egress, "SPIDER": shellclass.Egress, "CONNECT": shellclass.Egress,
	"CONNECTION": shellclass.Egress, "DIRECTORY": shellclass.Egress,
}

// fallback is opaque plus the classes of the words of sql.
func fallback(sql string) sqlclass.Result {
	out := cOpaque
	for _, w := range words(sql) {
		if c, ok := fallbackWords[w]; ok {
			out = sqlclass.Merge(out, set{c})
		}
	}
	return sqlclass.Result{Classes: out}
}

// words splits sql at every character that cannot be part of an unquoted
// identifier and upper-cases the parts.
func words(sql string) []string {
	return strings.FieldsFunc(strings.ToUpper(sql), func(c rune) bool {
		return c != '_' && c != '$' && !unicode.IsLetter(c) && !unicode.IsDigit(c)
	})
}
