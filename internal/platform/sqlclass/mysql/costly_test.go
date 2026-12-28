package mysql

import (
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

const mib = 1 << 20

// besideAnother is a text of size bytes that begins with n strings side by side.
func besideAnother(n, size int) string {
	s := "select" + strings.Repeat(" 'a'", n) + ",'"
	return s + strings.Repeat("a", size-len(s)-1) + "'"
}

// leading is a statement with a hint of n brackets, one in the other.
func leading(n int) string {
	return "select /*+ leading(" + strings.Repeat("a,(", n-1) + "a" + strings.Repeat(")", n) + " */ 1;"
}

// Many strings side by side in a long text are costly, whatever stands between
// them; the bound counts those of one place, and more of them in a shorter text.
func TestStringsSideBySide(t *testing.T) {
	const n = 1024
	pad := ",'" + strings.Repeat("a", mib/2) + "'"
	for name, c := range map[string]struct {
		sql  string
		want bool
	}{
		"at the bound":                 {besideAnother(n, mib), false},
		"at it, quotes in a comment":   {besideAnother(n, mib-9) + " /* '' */", false},
		"past the bound":               {besideAnother(n+1, mib), true},
		"at it in half the length":     {besideAnother(2*n, mib/2), false},
		"past it in half the length":   {besideAnother(2*n+1, mib/2), true},
		"at the end of the text":       {"select 1" + pad + "," + strings.Repeat(" 'a'", 2*n), true},
		"in the second statement":      {"select 1" + pad + "; select" + strings.Repeat(" 'a'", 2*n), true},
		"double quotes":                {"select" + strings.Repeat(` "a"`, 2*n) + pad, true},
		"both quotes without a blank":  {"select" + strings.Repeat(`'a'"a"`, n) + pad, true},
		"comments between":             {"select" + strings.Repeat("/* , */'a'", 2*n) + pad, true},
		"comments to the line end":     {"select" + strings.Repeat(" 'a'-- ,\n", 2*n) + pad, true},
		"comments behind #":            {"select" + strings.Repeat(" 'a'#,\n", 2*n) + pad, true},
		"executable comments":          {"select" + strings.Repeat("/*! 'a'*/ 'a'", n) + pad, true},
		"the blanks of the lexer":      {"select" + strings.Repeat("'a'\t'a'\n'a'\v'a'\f'a'\r'a'\x85'a'\xa0", 2*n/7+1) + pad, true},
		"strings with a comma":         {"select" + strings.Repeat(" ','", 2*n) + pad, true},
		"a string of quotes":           {"select '" + strings.Repeat("''", mib/4) + "'" + pad, false},
		"a string of double quotes":    {"select '" + strings.Repeat(`" "`, mib/6) + "'" + pad, false},
		"many of them in a comment":    {"select 1 /*" + strings.Repeat(" 'a'", 2*n) + "*/" + pad, false},
		"a byte no token begins with":  {"select 1 \x00" + strings.Repeat(" 'a'", 2*n) + pad, false},
		"many strings in a short text": {"select" + strings.Repeat(" 'a'", 8000), false},
	} {
		assert.Equal(t, c.want, costlyForm(c.sql), name)
	}
}

// SET CONFIG and CREATE or ALTER RESOURCE GROUP are never parsed, however they
// are written and wherever they stand. A setting or a column of that name is.
func TestStatementsOfTiDB(t *testing.T) {
	for sql, want := range map[string]bool{
		"set config a a-a=1":                                       true,
		"SET CONFIG 'a' a.a=1":                                     true,
		"SeT\n\tCoNfIg tikv a.a=1":                                 true,
		"set/* a */config-- a\na a=1":                              true,
		"/*! set config a a=1 */":                                  true,
		"/*!50000 set*/ config a a=1":                              true,
		"/*M! set config a a=1 */":                                 true,
		"/*M!100100 set */ /*!80000 config */ a a=1":               true,
		"select 1; set config a a=1":                               true,
		"begin; set config a a=1; commit":                          true,
		"create procedure p() begin set config a a=1; end":         true,
		"create procedure p() l: begin set config a a=1; end l":    true,
		"create procedure p() if 1 then set config a a=1; end if":  true,
		"create resource group a ru_per_sec=1":                     true,
		"create resource group if not exists a ru_per_sec=1":       true,
		"ALTER RESOURCE GROUP a QUERY_LIMIT=(RU 1)":                true,
		"alter/**/resource/*! group */a query_limit=(ru 1)":        true,
		"select 1; alter resource group a query_limit=(ru 1)":      true,
		"update t set config='a', b=1":                             false,
		"update t set config := 1":                                 false,
		"update config set config.a=1":                             false,
		"update config set config . a=1":                           false,
		"update t set `config`='a'":                                false,
		"insert into t set config = 'set config a a=1'":            false,
		"select 1 resource group by a":                             false,
		"select config, resource from t -- set config a a=1":       false,
		"set resource group a":                                     false,
		"drop resource group a":                                    false,
		"prepare s from 'set config a a=1'":                        false, // opaque as every PREPARE: the text in it is not parsed
		"execute immediate 'alter resource group a query_limit=1'": false,
	} {
		assert.Equal(t, want, costlyForm(mariaComments(sql)), sql)
	}
	for _, sql := range []string{
		"set config a a=1", "prepare s from 'set config a a=1'",
		"create resource group a ru_per_sec=1", "alter resource group a ru_per_sec=1", // of TiDB
		"create resource group a type=user vcpu=2-3 thread_priority=10", "alter resource group a vcpu=0-63", "alter resource group a disable force", // of MySQL
		"set resource group a", "set resource group a for 14, 78", "drop resource group a force",
	} {
		assert.Equal(t, cOpaque, Parser{}.Classify(sql, sqlclass.Options{}).Classes, sql)
	}
}

// Tables, columns, aliases and variables may have the names of the statements
// that are not parsed.
func TestConfigAndResourceAreNames(t *testing.T) {
	for sql, want := range map[string]set{
		"select config, resource from config join resource on config.id=resource.id": cRead,
		"select 1 as resource group by a":                                            cRead,
		"select a config from t resource group by resource":                          cRead,
		"set @config=1, @resource=2":                                                 cRead,
		"set config=1":                                                               cRead,
		"set config:=1":                                                              cRead,
		"set config.a=1":                                                             cPrivilege,
		"update config set config='a', resource=1":                                   cDestructive,
		"update resource set config.a=1":                                             cDestructive,
		"insert into config set config=1 on duplicate key update config=2":           cWrite,
		"create table resource (config int, resource int)":                           cWrite,
		"alter table resource add config int":                                        cWrite,
		"create view resource as select 1":                                           cWrite,
		"create procedure p() begin declare config int; set config=1; end":           cWrite,
	} {
		assert.Equal(t, want, Parser{}.Classify(sql, sqlclass.Options{}).Classes, sql)
	}
}

// Brackets are bounded in the hints of a text together, not outside of them.
func TestNestedHints(t *testing.T) {
	for name, c := range map[string]struct {
		sql  string
		want bool
	}{
		"few":              {leading(700), false},
		"many":             {leading(730), true},
		"in many hints":    {strings.Repeat(leading(300), 20), true},
		"in upper case":    {strings.ToUpper(leading(1000)), true},
		"names of them":    {"select /*+ leading(" + strings.Repeat("`)`,(", 1000) + "a" + strings.Repeat(")", 1001) + " */ 1", true},
		"behind a string":  {"select '/*+', (select 1); " + leading(1000), true},
		"of a long script": {strings.Repeat("select /*+ max_execution_time(1000) no_index_merge(a) */ a from t;\n", 10_000), false},
		"in a plain text":  {repeated("insert into t values ('/*+ leading('", ",('/*+ a((((')", mib-100), false},
		"no hint":          {"select 1 /*+ " + strings.Repeat("(", 5000) + " */", false},
	} {
		assert.Equal(t, c.want, costlyForm(c.sql), name)
	}
}

// Such a text is opaque and keeps the classes of its words, as a text the
// parser refuses.
func TestCostlyFormsAreOpaque(t *testing.T) {
	classes := func(sql string) set { return Parser{}.Classify(sql, sqlclass.Options{}).Classes }
	assert.Equal(t, cRead, classes(besideAnother(1024, mib)))
	assert.Equal(t, cOpaque, classes(besideAnother(1025, mib)))
	assert.ElementsMatch(t, set{shellclass.Opaque, shellclass.Egress}, classes(besideAnother(1025, mib-20)+" into outfile 'a'"))
}

// None of them takes the parser more than a part of what it took before.
func TestCostlyFormsAllocateLittle(t *testing.T) {
	for name, sql := range map[string]string{
		"SET CONFIG":     repeated("set config a a", "-a", 64<<10) + "=1",
		"RESOURCE GROUP": repeated("alter resource group a query_limit=(ru 1", " ru 1", mib-100) + ")",
		"strings":        repeated("select", " 'a'", mib-100),
		"hints":          strings.Repeat(leading(9000), 20),
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		assert.Contains(t, Parser{}.Classify(sql, sqlclass.Options{}).Classes, shellclass.Opaque, name)
		runtime.ReadMemStats(&after)
		assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(64*mib), name)
	}
}

// Texts people send keep their class at any length: rows and long strings,
// those with a character set, and a few strings side by side.
func TestOrdinaryStringsKeepTheirClass(t *testing.T) {
	const long = sqlclass.MaxText - 100
	for name, c := range map[string]struct {
		sql  string
		want set
	}{
		"rows of mysqldump":           {repeated("INSERT INTO `t` VALUES (1,'it\\'s','')", ",(2,'a ''b'' \"c\"','2026-12-28 10:11:12',_binary 'x',NULL)", long) + ";", cWrite},
		"rows with a blank":           {repeated("insert into t values (1, 'a')", ", (2, 'b')", long), cWrite},
		"rows of double quotes":       {repeated(`insert into t values (1,"a")`, `,(2,"b 'c'")`, long), cWrite},
		"rows of two strings each":    {repeated("insert into t values ('a')", ",('a'\n'b')", long), cWrite},
		"with a character set":        {repeated("insert into t values (_utf8mb4'a')", ",(_utf8mb4'b')", long), cWrite},
		"national":                    {repeated("insert into t values (N'a')", ",(N'b')", long), cWrite},
		"hexadecimal and bits":        {repeated("insert into t values (x'61')", ",(x'61',b'1',0x61)", long), cWrite},
		"a text of 100 lines":         {repeated("insert into t values ('a'", "\n'"+strings.Repeat("a", 10_000)+"'", long) + ")", cWrite},
		"names of columns as strings": {repeated("select 1 'a'", ", 1 'a'", long), cRead},
	} {
		assert.Equal(t, c.want, Parser{}.Classify(c.sql, sqlclass.Options{}).Classes, name)
	}
}
