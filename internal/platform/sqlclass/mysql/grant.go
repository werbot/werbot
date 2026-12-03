package mysql

import (
	"github.com/pingcap/tidb/pkg/parser/ast"

	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// privileged classes the account and server statements: GRANT and REVOKE
// also name the objects whose privileges they change.
func (r *refs) privileged(s ast.StmtNode) set {
	switch s := s.(type) {
	case *ast.GrantStmt:
		return r.grant(s.Level)
	case *ast.RevokeStmt:
		return r.grant(s.Level)
	}
	return cPrivilege
}

// grant records the object of a grant level as a table: "<db>.*" for a
// database ("*" alone is the current one), "<db>.<object>" for a table or
// routine. The global level *.* names every database: opaque.
func (r *refs) grant(l *ast.GrantLevel) set {
	switch {
	case l == nil:
	case l.Level == ast.GrantLevelGlobal:
		return sqlclass.Merge(cPrivilege, cOpaque)
	case l.Level == ast.GrantLevelDB:
		r.tables = append(r.tables, r.name(l.DBName, "*"))
	default:
		r.tables = append(r.tables, r.name(l.DBName, l.TableName))
	}
	return cPrivilege
}
