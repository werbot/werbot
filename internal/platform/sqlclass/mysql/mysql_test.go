package mysql

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

const (
	read      = shellclass.Read
	write     = shellclass.Write
	privilege = shellclass.Privilege
	secrets   = shellclass.Secrets
	egress    = shellclass.Egress
	opaque    = shellclass.Opaque
)

// expect checks that each text has class c (and is not transient).
func expect(t *testing.T, c shellclass.Class, texts ...string) {
	t.Helper()
	for _, sql := range texts {
		if r := classify(sql); !slices.Contains(r.Classes, c) || r.Transient {
			t.Errorf("%q: classes %v transient %v, want %s", sql, r.Classes, r.Transient, c)
		}
	}
}

// exact checks that each text has exactly the classes want.
func exact(t *testing.T, want []shellclass.Class, texts ...string) {
	t.Helper()
	for _, sql := range texts {
		if r := classify(sql); !slices.Equal(r.Classes, want) {
			t.Errorf("%q: classes %v, want %v", sql, r.Classes, want)
		}
	}
}

func TestClassifyMySQLRegistered(t *testing.T) {
	exact(t, []shellclass.Class{read}, "SELECT 1")
	if r := classify("SELECT '" + strings.Repeat("x", sqlclass.MaxText) + "'"); !slices.Equal(r.Classes, []shellclass.Class{opaque}) || !r.Transient {
		t.Errorf("text over MaxText: classes %v transient %v, want transient [opaque]", r.Classes, r.Transient)
	}
	defer func() {
		if recover() == nil {
			t.Error("a second Register(MySQL) did not panic")
		}
	}()
	sqlclass.Register(sqlclass.MySQL, Parser{})
}

func TestClassifyMySQLConcurrent(t *testing.T) {
	rows := loadCorpus(t)
	want := make([]sqlclass.Result, len(rows))
	for i, row := range rows {
		want[i] = classify(row.sql)
	}
	var wg sync.WaitGroup
	for g := range 64 {
		wg.Go(func() {
			for i := range 1000 {
				k := (g + i) % len(rows)
				if r := classify(rows[k].sql); !equal(r, want[k]) {
					t.Errorf("%q: %v, want %v", rows[k].sql, r, want[k])
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestSafeFuncs(t *testing.T) {
	exact(t, []shellclass.Class{read},
		"SELECT upper('a')", "SELECT count(*) FROM DUAL", "SELECT json_extract('{}', '$.a')", "SELECT now()",
		"SELECT date_format(now(), '%Y')", "SELECT coalesce(NULL, 1)", "SELECT sleep(0)", "SELECT lastval(s)")
	exact(t, []shellclass.Class{read, secrets}, "SELECT load_file('/tmp/x')")
	exact(t, []shellclass.Class{read, write}, "SELECT setval(s, 1)")
	// built in on one server only: a stored or loadable function on the other
	exact(t, []shellclass.Class{opaque, read}, "SELECT sformat('{}', 1)", "SELECT nvl(NULL, 1)",
		"SELECT natural_sort_key('a')", "SELECT regexp_like('a', 'b')", "SELECT uuid_to_bin(uuid())",
		"SELECT format_pico_time(1)", "SELECT any_value(1)", "SELECT json_pretty('{}')", "SELECT icu_version()")
	for name, c := range funcClass {
		if safeFuncs[name] {
			t.Errorf("function %s is both safe and %s", name, c)
		}
	}
}

func TestLexingSettings(t *testing.T) {
	expect(t, privilege,
		"SET sql_mode = 'NO_BACKSLASH_ESCAPES'", "SET @@SESSION.sql_mode = CONCAT(@@sql_mode, ',ANSI_QUOTES')",
		"SET sql_mode = @m", "SET sql_mode = DEFAULT", "SET sql_mode = 4", "SET SESSION sql_mode = 'traditional, ansi'",
		"SET NAMES gbk", "SET NAMES big5", "SET NAMES DEFAULT", "SET CHARACTER SET sjis", "SET CHARACTER SET gbk",
		"SET character_set_client = big5", "SET @@character_set_client = 'cp932'", "SET GLOBAL sql_mode = ''",
		"SET @@PERSIST.sql_mode = ''", "SET @@PERSIST_ONLY.character_set_client = utf8mb4")
	exact(t, []shellclass.Class{read},
		"SET sql_mode = 'STRICT_TRANS_TABLES'", "SET sql_mode = ''", "SET NAMES utf8mb4", "SET NAMES latin1",
		"SET NAMES 'utf8mb4' COLLATE utf8mb4_bin", "SET CHARACTER SET utf8mb4", "SET character_set_client = utf8mb4",
		"SET @sql_mode = 'ANSI_QUOTES'")
	exact(t, []shellclass.Class{opaque},
		"SET NAMES gbk; SELECT 1", "SET sql_mode = ''; SELECT 1", "SET NAMES utf8mb4; SELECT 1")
	exact(t, []shellclass.Class{read}, "SELECT 1; SET NAMES utf8mb4")
}

// protectedForms changes the protected setting name by every statement form.
func protectedForms(name string) []string {
	return []string{
		"SET " + name + " = 1", "SET SESSION " + name + " = 1", "SET @@" + name + " = 1",
		"SET @@SESSION." + strings.ToUpper(name) + " = 1", "SET LOCAL " + name + " = 1", "SET GLOBAL " + name + " = 1",
		"SET @x = 1, " + name + " = 1", "SET @@PERSIST." + name + " = 1", "SET @@PERSIST_ONLY." + name + " = 1",
	}
}

func TestProtectedParamsMySQL(t *testing.T) {
	for _, name := range sqlclass.ProtectedParams {
		expect(t, privilege, protectedForms(name)...)
	}
	expect(t, privilege, "SET TRANSACTION READ WRITE", "SET SESSION TRANSACTION READ WRITE",
		"SET TRANSACTION ISOLATION LEVEL READ UNCOMMITTED", "SET SESSION TRANSACTION ISOLATION LEVEL SERIALIZABLE",
		"START TRANSACTION READ WRITE")
	exact(t, []shellclass.Class{read}, "SET @x = 1", "SET sort_buffer_size = 1", "START TRANSACTION READ ONLY", "BEGIN")
}

func TestOptimizerHintsPrivilege(t *testing.T) {
	expect(t, privilege, "SELECT /*+ MAX_EXECUTION_TIME(0) */ 1",
		"UPDATE /*+ SET_VAR(sql_safe_updates=0) */ t SET a = 1 WHERE id = 1",
		"DELETE /*+ SET_VAR(x=1) */ FROM t WHERE id = 1", "INSERT /*+ SET_VAR(x=1) */ INTO t VALUES (1)",
		"SELECT * FROM t WHERE a IN (SELECT /*+ SET_VAR(x=1) */ a FROM u)", "REPLACE /*+ SET_VAR(x=1) */ INTO t VALUES (1)",
		"SELECT /*+ MAX_EXECUTION_TIME(0) BADHINT(( */ 1", "SELECT/*+max_execution_time(-1)*/1")
	exact(t, []shellclass.Class{read}, "SELECT /*+ BKA(t) */ * FROM t")
}

func TestMySQLSchemaIsSecrets(t *testing.T) {
	expect(t, secrets, "SELECT * FROM mysql.slave_master_info", "SELECT * FROM MySQL.User",
		"SHOW CREATE TABLE mysql.user", "DESCRIBE mysql.db", "TABLE mysql.user", "USE MYSQL",
		"SELECT * FROM t WHERE EXISTS (SELECT 1 FROM mysql.global_priv)", "SHOW CREATE USER a",
		"SELECT LOAD_FILE('/tmp/x')", "DELETE FROM mysql.user WHERE user = 'x'")
	exact(t, []shellclass.Class{read}, "SELECT * FROM mysqlx.user", "SELECT * FROM user")
}

func TestRemoteEnginesAreEgress(t *testing.T) {
	expect(t, egress,
		"CREATE TABLE f (a int) ENGINE=FEDERATED CONNECTION='mysql://u@h/d/t'", "CREATE TABLE f (a int) ENGINE=federated",
		"CREATE TABLE f (a int) ENGINE=SPIDER", "CREATE TABLE c (a int) ENGINE=CONNECT TABLE_TYPE=CSV FILE_NAME='/tmp/x'",
		"CREATE TABLE d (a int) DATA DIRECTORY='/tmp/x'", "CREATE TABLE d (a int) INDEX DIRECTORY='/tmp/x'",
		"ALTER TABLE t ENGINE=FEDERATED", "ALTER TABLE t CONNECTION='mysql://u@h/d/t'",
		"ALTER TABLE t ADD PARTITION (PARTITION p1 VALUES LESS THAN (10) DATA DIRECTORY = '/tmp/x')",
		"CREATE SERVER s FOREIGN DATA WRAPPER mysql OPTIONS (HOST 'h')", "SELECT a INTO DUMPFILE '/tmp/x' FROM t")
	expect(t, privilege, "CHANGE MASTER TO MASTER_HOST = 'h'", "SET PERSIST_ONLY max_connections = 1")
	exact(t, []shellclass.Class{write}, "CREATE TABLE t (a int) ENGINE=InnoDB")
}

func TestStatementTargetsFromFields(t *testing.T) {
	for sql, want := range map[string][]string{
		"OPTIMIZE TABLE t":       {"t"},
		"ANALYZE TABLE t":        {"t"},
		"LOCK TABLES t WRITE":    {"t"},
		"RENAME TABLE a TO b":    {"a", "b"},
		"TRUNCATE t":             {"t"},
		"SELECT NEXTVAL(s)":      {"s"},
		"DROP DATABASE d":        {"d.*"},
		"ALTER TABLE t RENAME u": {"t", "u"},
	} {
		r := classify(sql)
		if !slices.Equal(r.WriteTables, want) || !slices.Equal(r.Tables, want) {
			t.Errorf("%q: tables %v write tables %v, want %v for both", sql, r.Tables, r.WriteTables, want)
		}
	}
}

func TestFunctionsAlwaysWalked(t *testing.T) {
	expect(t, secrets, "SET @x = LOAD_FILE('/tmp/x')", "DO LOAD_FILE('/tmp/x')", "CALL p(LOAD_FILE('/tmp/x'))",
		"SHOW TABLES WHERE LOAD_FILE('/tmp/x') IS NULL", "UPDATE t SET a = LOAD_FILE('/tmp/x') WHERE id = 1",
		"EXPLAIN SELECT LOAD_FILE('/tmp/x')")
	expect(t, opaque, "INSERT INTO t VALUES (myudf(1))", "DELETE FROM t WHERE id = app.f()", "SET @x = myudf()",
		"SELECT app.upper('a')", "SELECT app.nextval(s)",
		"SELECT char_func(1)", "SELECT `insert_func`('a', 1, 1, 'b')", "SELECT CHAR(65) FROM t WHERE 'char_func' = ''",
		"SELECT approx_count_distinct(a) FROM t", "SELECT approx_percentile(a, 50) FROM t",
		"SELECT `now`()", "SELECT now ()", "SELECT mid\n('a', 1, 1)", "SELECT sysdate/* x */()", "SELECT count (a) FROM t",
		"SELECT `count`(a) FROM t", "SELECT std (a) FROM t", "SELECT `load_file`('/tmp/x')", "SELECT lag (a) OVER () FROM t",
		"SELECT * FROM t WHERE a = {fn `now`()}", "SELECT * FROM t WHERE a = {fn now ()}", "SELECT * FROM t WHERE a IN ({x `now`()})",
		"INSERT INTO t VALUES ({fn `now`()})", "INSERT INTO t VALUES ({fn now ()})", "SELECT {fn now()} AS n")
	exact(t, []shellclass.Class{read}, "SELECT now(), count(*), std(a), lag(a) OVER (), mid('a', 1, 1) FROM t")
}

func equal(a, b sqlclass.Result) bool {
	return slices.Equal(a.Classes, b.Classes) && slices.Equal(a.Tables, b.Tables) &&
		slices.Equal(a.WriteTables, b.WriteTables) && a.Statements == b.Statements && a.Transient == b.Transient
}
