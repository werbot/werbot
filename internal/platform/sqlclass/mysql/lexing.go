package mysql

import (
	"slices"
	"strings"

	"github.com/pingcap/tidb/pkg/parser/ast"

	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// The server splits and lexes a text with the session sql_mode and
// character_set_client. Values the parser does not lex alike can hide
// statements from it, so changing them is privilege.
var (
	// unsafeModes change how quotes and backslashes are lexed (directly or
	// as combination modes holding ANSI_QUOTES).
	unsafeModes = []string{"NO_BACKSLASH_ESCAPES", "ANSI_QUOTES", "ANSI", "ORACLE", "MSSQL", "DB2", "POSTGRESQL", "MAXDB"}
	// safeCharsets never hold the byte 0x5C (backslash) inside a multibyte
	// character: a SET to one of them is read.
	safeCharsets = []string{"utf8mb4", "utf8mb3", "utf8", "latin1", "ascii", "binary"}
	// unsafeCharsets can hold the byte 0x5C inside a multibyte character: a
	// session in one of them lexes texts unlike the parser.
	unsafeCharsets = []string{"big5", "cp932", "gbk", "gb18030", "sjis"}
)

// setClasses: a global, persisted or instance setting, a protected setting or
// a lexing setting to a value the parser does not follow is privilege.
func setClasses(s *ast.SetStmt) set {
	if slices.ContainsFunc(s.Variables, privileged) {
		return cPrivilege
	}
	return cRead
}

// privileged: the parser keeps a scope it does not strip in the name
// (@@PERSIST.x is "persist.x", @@PERSIST_ONLY.x is "persist_only.x").
func privileged(v *ast.VariableAssignment) bool {
	switch {
	case v.IsGlobal || v.IsInstance, v.IsSystem && strings.Contains(v.Name, "."):
		return true
	case lexing(v):
		return !safeLexing(v)
	}
	// SET TRANSACTION ISOLATION LEVEL (next transaction) is tx_isolation_one_shot.
	return v.IsSystem && sqlclass.Protected(strings.TrimSuffix(v.Name, "_one_shot"))
}

// setsLexing reports a SET of a lexing setting: the server lexes the rest of
// the text with the new value.
func setsLexing(s ast.StmtNode) bool {
	set, ok := s.(*ast.SetStmt)
	return ok && slices.ContainsFunc(set.Variables, lexing)
}

// lexing reports SET NAMES, SET CHARACTER SET, sql_mode and character_set_client.
func lexing(v *ast.VariableAssignment) bool {
	if v.Name == ast.SetNames || v.Name == ast.SetCharset {
		return true
	}
	return v.IsSystem && (strings.EqualFold(v.Name, "sql_mode") || strings.EqualFold(v.Name, "character_set_client"))
}

// safeLexing reports a literal value the parser lexes alike: a sql_mode
// without unsafe modes or a safe character set.
func safeLexing(v *ast.VariableAssignment) bool {
	val, ok := literal(v.Value)
	if !ok {
		return false
	}
	if strings.EqualFold(v.Name, "sql_mode") {
		return !unsafeSQLMode(val)
	}
	return slices.ContainsFunc(safeCharsets, func(c string) bool { return strings.EqualFold(c, val) })
}

// UnsafeLexing reports a session state the parser does not lex alike: a
// sql_mode holding an unsafe mode or a character_set_client in unsafeCharsets.
func UnsafeLexing(mode, charset string) bool {
	return unsafeSQLMode(mode) || slices.ContainsFunc(unsafeCharsets, func(c string) bool { return strings.EqualFold(c, charset) })
}

// unsafeSQLMode reports a sql_mode (a comma list, any case) holding a mode
// the parser does not lex alike.
func unsafeSQLMode(mode string) bool {
	return slices.ContainsFunc(strings.Split(mode, ","), func(m string) bool {
		return slices.ContainsFunc(unsafeModes, func(u string) bool { return strings.EqualFold(u, strings.TrimSpace(m)) })
	})
}

// literal returns a string constant or a bare identifier; DEFAULT, numbers,
// variables and expressions are not literals.
func literal(e ast.ExprNode) (string, bool) {
	switch e := e.(type) {
	case ast.ValueExpr:
		s, ok := e.GetValue().(string)
		return s, ok
	case *ast.ColumnNameExpr:
		n := e.Name
		return n.Name.O, n.Schema.O == "" && n.Table.O == ""
	}
	return "", false
}
