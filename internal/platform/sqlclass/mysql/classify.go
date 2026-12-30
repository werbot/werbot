package mysql

import (
	"slices"
	"strings"

	"github.com/pingcap/tidb/pkg/parser/ast"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// statement returns the classes of the statement type and records its write
// targets. A statement type not listed here is opaque (CALL, PREPARE,
// EXECUTE among them).
func (r *refs) statement(s ast.StmtNode) set {
	switch s := s.(type) {
	case *ast.SetOprStmt, *ast.HelpStmt, *ast.DoStmt, *ast.CommitStmt, *ast.RollbackStmt,
		*ast.SavepointStmt, *ast.ReleaseSavepointStmt, *ast.UnlockTablesStmt, *ast.DeallocateStmt:
		return cRead
	case *ast.GrantStmt, *ast.GrantRoleStmt, *ast.GrantProxyStmt, *ast.RevokeStmt, *ast.RevokeRoleStmt,
		*ast.CreateUserStmt, *ast.AlterUserStmt, *ast.DropUserStmt, *ast.RenameUserStmt, *ast.SetPwdStmt,
		*ast.SetRoleStmt, *ast.SetDefaultRoleStmt, *ast.FlushStmt, *ast.KillStmt, *ast.ShutdownStmt,
		*ast.RestartStmt, *ast.AlterInstanceStmt, *ast.BinlogStmt:
		return r.privileged(s)
	case *ast.SelectStmt:
		if locks(s) {
			return cWrite
		}
		return cRead
	case *ast.ShowStmt:
		return r.show(s)
	case *ast.BeginStmt:
		return begin(s)
	case *ast.ExplainStmt:
		return r.explain(s)
	case *ast.UseStmt:
		return r.use(s)
	case *ast.SetStmt:
		return setClasses(s)
	}
	return r.change(s)
}

// use: the statements after it run in its database, whose name then stands
// before each of their tables. No database has a name over maxName.
func (r *refs) use(s *ast.UseStmt) set {
	if len(s.DBName) > maxName {
		return cOpaque
	}
	r.tables = append(r.tables, r.name(s.DBName, "*"))
	r.db = s.DBName
	return cRead
}

// show: SHOW CREATE USER and SHOW GRANTS (MariaDB prints password hashes)
// are secrets; the database and the procedure shown are tables. The table
// of SHOW … FROM t FROM db is db.t.
func (r *refs) show(s *ast.ShowStmt) set {
	if s.DBName != "" {
		r.tables = append(r.tables, r.name(s.DBName, "*"))
		if s.Table != nil && s.Table.Schema.O == "" {
			s.Table.Schema = ast.NewCIStr(s.DBName)
		}
	}
	if t := s.Procedure; t != nil {
		r.tables = append(r.tables, r.name(t.Schema.O, t.Name.O))
	}
	if s.Tp == ast.ShowCreateUser || s.Tp == ast.ShowGrants {
		return set{shellclass.Read, shellclass.Secrets}
	}
	return cRead
}

// begin: READ WRITE overrides a read-only session default.
func begin(s *ast.BeginStmt) set {
	if slices.Contains(words(s.Text()), "WRITE") {
		return cPrivilege
	}
	return cRead
}

// explain: EXPLAIN without ANALYZE does not run the statement; the walk still
// adds the classes of its functions.
func (r *refs) explain(s *ast.ExplainStmt) set {
	if s.Analyze {
		return r.statement(s.Stmt)
	}
	r.dry = true
	return cRead
}

// change classes the statements that change data or schema and records their
// targets.
func (r *refs) change(s ast.StmtNode) set {
	switch s := s.(type) {
	case *ast.InsertStmt:
		r.joinTargets(s.Table.TableRefs, nil)
		return cWrite
	case *ast.UpdateStmt:
		r.joinTargets(s.TableRefs.TableRefs, namesOf(s.With))
		return filtered(s.Where)
	case *ast.DeleteStmt:
		r.joinTargets(s.TableRefs.TableRefs, namesOf(s.With))
		return filtered(s.Where)
	case *ast.LoadDataStmt:
		r.write(s.Table)
		if s.FileLocRef == ast.FileLocServerOrRemote {
			return cEgressWrite
		}
		return cWrite
	case *ast.CreateTableStmt:
		r.write(s.Table)
		r.merged(s.Options)
		return createTable(s)
	case *ast.AlterTableStmt:
		return r.alterTable(s)
	}
	if db, c, ok := database(s); ok {
		r.writeDB(db)
		return c
	}
	return r.named(s)
}

// database returns the database a statement creates, alters or drops.
func database(s ast.StmtNode) (string, set, bool) {
	switch s := s.(type) {
	case *ast.CreateDatabaseStmt:
		return s.Name.O, cWrite, true
	case *ast.AlterDatabaseStmt:
		return s.Name.O, cWrite, true
	case *ast.DropDatabaseStmt:
		return s.Name.O, cDestructive, true
	}
	return "", nil, false
}

// filtered classes UPDATE and DELETE: without WHERE every row changes.
func filtered(where ast.ExprNode) set {
	if where == nil {
		return cDestructive
	}
	return cWrite
}

// named classes the statements whose targets are table names.
func (r *refs) named(s ast.StmtNode) set {
	if t, ok := created(s); ok {
		for _, n := range t {
			r.write(n)
		}
		return cWrite
	}
	if t, ok := dropped(s); ok {
		for _, n := range t {
			r.write(n)
		}
		return cDestructive
	}
	return cOpaque
}

func created(s ast.StmtNode) ([]*ast.TableName, bool) {
	switch s := s.(type) {
	case *ast.CreateIndexStmt:
		return []*ast.TableName{s.Table}, true
	case *ast.CreateViewStmt:
		return []*ast.TableName{s.ViewName}, true
	case *ast.CreateSequenceStmt:
		return []*ast.TableName{s.Name}, true
	case *ast.ProcedureInfo:
		return []*ast.TableName{s.ProcedureName}, true
	case *ast.RenameTableStmt:
		return renamed(s), true
	case *ast.LockTablesStmt:
		return locked(s), true
	case *ast.AnalyzeTableStmt:
		return s.TableNames, true
	case *ast.OptimizeTableStmt:
		return s.Tables, true
	}
	return nil, false
}

func renamed(s *ast.RenameTableStmt) []*ast.TableName {
	var t []*ast.TableName
	for _, tt := range s.TableToTables {
		t = append(t, tt.OldTable, tt.NewTable)
	}
	return t
}

func locked(s *ast.LockTablesStmt) []*ast.TableName {
	var t []*ast.TableName
	for _, l := range s.TableLocks {
		t = append(t, l.Table)
	}
	return t
}

func dropped(s ast.StmtNode) ([]*ast.TableName, bool) {
	switch s := s.(type) {
	case *ast.DropTableStmt:
		return s.Tables, true
	case *ast.DropIndexStmt:
		return []*ast.TableName{s.Table}, true
	case *ast.DropSequenceStmt:
		return s.Sequences, true
	case *ast.DropProcedureStmt:
		return []*ast.TableName{s.ProcedureName}, true
	case *ast.TruncateTableStmt:
		return []*ast.TableName{s.Table}, true
	}
	return nil, false
}

// dropSpecs lose data or schema objects.
var dropSpecs = []ast.AlterTableType{
	ast.AlterTableDropColumn, ast.AlterTableDropPrimaryKey, ast.AlterTableDropIndex,
	ast.AlterTableDropForeignKey, ast.AlterTableDropPartition, ast.AlterTableTruncatePartition,
	ast.AlterTableRemovePartitioning, ast.AlterTableDropCheck, ast.AlterTableDropStatistics,
	ast.AlterTableDropFirstPartition, ast.AlterTableDropMaskingPolicy,
	ast.AlterTableDiscardTablespace, ast.AlterTableDiscardPartitionTablespace,
}

// alterTable: each specification adds its class, as in the PostgreSQL parser.
func (r *refs) alterTable(s *ast.AlterTableStmt) set {
	r.write(s.Table)
	var out set
	for _, sp := range s.Specs {
		r.write(sp.NewTable)
		r.merged(sp.Options)
		c := cWrite
		if slices.Contains(dropSpecs, sp.Tp) {
			c = cDestructive
		}
		out = sqlclass.Merge(out, c)
		if remote(sp.Options) || remoteParts(sp.PartDefinitions) || (sp.Partition != nil && remoteParts(sp.Partition.Definitions)) {
			out = sqlclass.Merge(out, cEgress)
		}
	}
	if out == nil {
		return cWrite
	}
	return out
}

func createTable(s *ast.CreateTableStmt) set {
	if remote(s.Options) || (s.Partition != nil && remoteParts(s.Partition.Definitions)) {
		return cEgressWrite
	}
	return cWrite
}

// merged records the tables of a MERGE table (UNION=(…)): reading it reads them.
func (r *refs) merged(opts []*ast.TableOption) {
	for _, o := range opts {
		if o.Tp == ast.TableOptionUnion {
			for _, t := range o.TableNames {
				r.table(t)
			}
		}
	}
}

// remoteEngines read or write tables of other servers or plain files.
var remoteEngines = []string{"FEDERATED", "SPIDER", "CONNECT"}

// remote reports table options that reach other servers or other paths.
func remote(opts []*ast.TableOption) bool {
	return slices.ContainsFunc(opts, func(o *ast.TableOption) bool {
		switch o.Tp {
		case ast.TableOptionConnection, ast.TableOptionDataDirectory, ast.TableOptionIndexDirectory:
			return true
		case ast.TableOptionEngine:
			return slices.ContainsFunc(remoteEngines, func(e string) bool { return strings.EqualFold(e, o.StrValue) })
		}
		return false
	})
}

// remoteParts reports remote options of partitions and subpartitions.
func remoteParts(defs []*ast.PartitionDefinition) bool {
	return slices.ContainsFunc(defs, func(d *ast.PartitionDefinition) bool {
		return remote(d.Options) || slices.ContainsFunc(d.Sub, func(s *ast.SubPartitionDefinition) bool { return remote(s.Options) })
	})
}
