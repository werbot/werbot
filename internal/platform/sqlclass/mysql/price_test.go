package mysql

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// Rows of an INSERT need no dear place up to the longest text, nor does a text
// of few tokens. What the parser makes more of does unless it is shorter.
func TestPrice(t *testing.T) {
	const long = sqlclass.MaxText - 100
	for name, c := range map[string]struct {
		sql  string
		want bool
	}{
		"ordinary rows":                {repeated("insert into t values (1)", ordinaryRow, long), true},
		"rows of one digit":            {inserted(170_000), true},
		"more rows of one digit":       {inserted(190_000), false},
		"many columns":                 {repeated("select 1", ",1", 110_000), true},
		"more columns":                 {repeated("select 1", ",1", 130_000), false},
		"columns in rows":              {repeated("insert into t values ((select 1", ",1", 130_000) + "))", false},
		"tables":                       {tables(80_000), true},
		"more tables":                  {tables(100_000), false},
		"5 joins in each statement":    {repeated("", joins(5)+";", 180_000), true},
		"tables between joins":         {joins(58) + " join (" + repeated("a", ",a", 20_000) + ") join a", true},
		"more tables between joins":    {joins(58) + " join (" + repeated("a", ",a", 40_000) + ") join a", false},
		"some strings side by side":    {"select" + strings.Repeat(" 'a'", 80), true},
		"many strings side by side":    {"select" + strings.Repeat(" 'a'", 100), false},
		"one long string":              {repeated("select '", ",", long) + "'", true},
		"rows behind a hint":           {repeated("insert /*+ set_var(sort_buffer_size=1048576) */ into t values (1)", ordinaryRow, long), true},
		"a long hint":                  {repeated("select /*+ hash_join(a", ",a", 100_000) + ") */ 1", false},
		"a long hint after a short":    {repeated("select /*+ a() */ 1, (select /*+ hash_join(a", ",a", 100_000) + ") */ 1)", false},
		"many hints":                   {repeated("select 1", ",(select /*+ */ 1)", 300_000), false},
		"colors in rows":               {repeated("insert into t values (1)", ",(12345,'Example Name','#ff8800','#','--','a longer note of an ordinary row, as people write them')", long), true},
		"a script with comments":       {repeated("", "# a line that explains the next statement\nselect 1 from t where a = 5;\n", 400_000), true},
		"comments that open":           {repeated("select 1", "/*!", 3*50_000), false},
		"comments that close":          {repeated("select 1 /*!", "*//*!", 5*35_000), false},
		"comments of a line":           {repeated("select 1", "#\n", 2*70_000), false},
		"comments with two dashes":     {repeated("select 1", "-- \n", 4*70_000), false},
		"comments":                     {repeated("select 1", "/* a longer comment */", long), false},
		"code in comments":             {repeated("select 1", "/*!,1*/", 7*70_000), false},
		"strings side by side in rows": {repeated("insert into t values (1)", ",('a'\n'b')", 1100), false},
		"options of tables":            {repeated("alter table t engine innodb", " max_rows 1", 40_000), true},
		"more options of tables":       {repeated("alter table t engine innodb", " max_rows 1", 60_000), false},
		"options behind brackets":      {repeated("create table t (a int)", " max_rows 1", 60_000), false},
		"columns of tables":            {repeated("create table t (a int", ",a int", 150_000) + ")", true},
		"options of columns":           {repeated("create table t (a int", ",a int storage disk", 150_000) + ")", false},
		"a script behind a table":      {"create table t (a int);" + repeated("", "select 1 from t where a = 5;", 150_000), true},
		"values of partitions":         {repeated("alter table t partition by list (a) (partition p values in (1", ",1", 170_000) + "))", false},
		"a number the lexer panics on": {"select " + strings.Repeat("1", 100), false},
		"a byte no token begins with":  {"select 1 \x00" + tables(long), true}, // the parser ends there too
	} {
		assert.Equal(t, c.want, within(c.sql, maxPrice), name)
	}
}

// A text over mostPrice is not parsed: it is opaque and keeps the classes of
// its words. The longest INSERT of one digit in a row is parsed, that of one
// negative digit is not, and dumps of tables are: a change of the prices shows
// here first.
func TestTooDearIsOpaque(t *testing.T) {
	const (
		long    = sqlclass.MaxText - 100
		column  = ",`name` varchar(255) character set utf8mb4 not null default 'x' comment 'what it is'"
		options = " engine=InnoDB auto_increment=5 default charset=utf8mb4 collate=utf8mb4_0900_ai_ci comment='what it holds'"
	)
	for name, c := range map[string]struct {
		sql  string
		want set
	}{
		"ordinary rows":         {repeated("insert into t values (1)", ordinaryRow, long), cWrite},
		"rows of one digit":     {repeated("insert into t values (1)", ",(1)", long), cWrite},
		"rows of one, negative": {repeated("insert into t values (1)", ",(-1)", long), cOpaque},
		"many columns":          {repeated("select a", ",a", mostPrice/2-100), cRead},
		"more columns":          {repeated("select a", ",a", mostPrice/2+100), cOpaque},
		"a table":               {"create table t (id int" + strings.Repeat(column, 200) + strings.Repeat(",key `by_name` (`name`,`id`)", 50) + ")" + options, cWrite},
		"tables of a dump":      {repeated("", "drop table if exists `t`;create table `t` (`id` int not null auto_increment"+strings.Repeat(column, 8)+",primary key (`id`))"+options+";", 1000<<10), set{shellclass.Destructive, shellclass.Write}},
		"ALTER of a dump":       {repeated("", "alter table `orders` add constraint `orders_customer` foreign key (`customer_id`) references `customers` (`id`);", 250<<10), cWrite},
		"UNION of 100":          {repeated("select id, name, price from t where price > 10 and name like 'a%'", " union all select id, name, price from t where price > 10 and name like 'a%'", 7500), cRead},
		"options of tables":     {repeated("alter table t engine innodb", " encryption 'y'", 450<<10), cOpaque},
		"words of a dear text":  {repeated("select a", ",a", long) + " into outfile 'a'", set{shellclass.Egress, shellclass.Opaque}},
	} {
		assert.ElementsMatch(t, c.want, Parser{}.Classify(c.sql, sqlclass.Options{}).Classes, name)
	}
}
