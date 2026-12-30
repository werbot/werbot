package mysql

import (
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// joins is a statement of n joins.
func joins(n int) string { return "select 1 from a" + strings.Repeat(" join a", n) }

// More than maxJoins JOIN in one statement are dear, and so are fewer with
// very many tables; every other text keeps its classes, whatever its length.
func TestDearJoins(t *testing.T) {
	const long = sqlclass.MaxText - 1000
	for name, c := range map[string]struct {
		sql  string
		want bool
	}{
		"at the bound":                   {joins(maxJoins), false},
		"past the bound":                 {joins(maxJoins + 1), true},
		"past it in the first statement": {joins(maxJoins+1) + "; select 1", true},
		"with conditions":                {repeated("SELECT 1 FROM a", " INNER JOIN a ON 1", 18*(maxJoins+1)), true},
		"in executable comments":         {repeated("select 1 from a", "/*! Join*/ a", 12*(maxJoins+1)), true},
		"tables behind commas":           {joins(100) + " join (" + repeated("a", ",a", long) + ") join a", true},
		"brackets behind commas":         {joins(100) + " join (" + repeated("a", ",(a)", long) + ") join a", true},
		"STRAIGHT_JOIN":                  {repeated(joins(500), " straight_join a", long), true},
		"many statements of many":        {repeated("", joins(900)+repeated("", ",a", 9000)+";", 30*(6315+9001)), true},
		"60 tables":                      {joins(59), false},
		"60 tables, long IN list":        {repeated(joins(59)+" where a in (1", ",1234567", long) + ")", false},
		"60 tables, IN of strings":       {repeated(joins(59)+" where a in ('a'", ",'bc'", long) + ")", false},
		"60 tables behind commas":        {repeated("select 1 from a", ",a", 2*59), false},
		"many columns":                   {repeated("select a", ",a", 2*4095) + joins(59)[len("select 1"):], false},
		"at the bound, one in a comment": {joins(maxJoins) + " /* join */", false},
		"many statements":                {strings.Repeat(joins(5)+";\n", long/len(joins(5)+";\n")), false},
		"the word in rows":               {repeated("insert into t values ('a')", ",('please join us')", long), false},
		"the word in names":              {repeated("select 1", ",`join`", long), false},
		"the word in comments":           {repeated("select 1", "/* join */", long), false},
		"the word behind executable":     {repeated("select 1", "/*! */-- join\n", long), false},
	} {
		assert.Equal(t, c.want, dearJoins(c.sql), name)
	}
}

// A dear text is opaque and keeps the classes of its words, as a text the
// parser refuses.
func TestDearJoinsAreOpaque(t *testing.T) {
	classes := func(sql string) set { return Parser{}.Classify(sql, sqlclass.Options{}).Classes }
	assert.Equal(t, cRead, classes(joins(maxJoins)))
	assert.Equal(t, cOpaque, classes(joins(maxJoins+1)))
	assert.ElementsMatch(t, set{shellclass.Opaque, shellclass.Egress}, classes(joins(maxJoins+1)+" into outfile 'a'"))
}

// The lexer does not move past a byte no token begins with: the count ends
// there too, and the text is opaque. A # makes a comment of
// the rest, and behind a dot the first JOIN is a name.
func TestDearJoinsEndAtEveryByte(t *testing.T) {
	texts := []string{repeated("insert into t values ('a')", ",('please join us')", 19*(maxJoins+1)) + "\x00"}
	for b := range 256 {
		texts = append(texts, "select 1 from a"+string([]byte{byte(b)})+strings.Repeat(" join a", maxJoins+2))
	}
	got := make(chan set, len(texts))
	go func() {
		for _, sql := range texts {
			got <- Parser{}.Classify(sql, sqlclass.Options{}).Classes
		}
	}()
	limit := time.After(time.Minute)
	for i, sql := range texts {
		select {
		case classes := <-got:
			assert.Equal(t, i-1 != '#', slices.Contains(classes, shellclass.Opaque), "%d: %.30q", i, sql)
		case <-limit:
			require.FailNow(t, "the count does not end", "%.30q", sql)
		}
	}
}

// The count ends where the parser stops: behind that the lexer makes an error
// of every further token. The words in a comment have the joins counted.
func TestDearJoinsEndWithTheParse(t *testing.T) {
	allocated := func(sql string) uint64 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		require.Contains(t, Parser{}.Classify(sql, sqlclass.Options{}).Classes, shellclass.Opaque)
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	for name, part := range map[string]string{"brackets nested too deep": "(", "numbers too large": "1e999 "} {
		text := func(word string) string {
			return repeated("select 1 /*"+strings.Repeat(word, maxJoins+1)+"*/ ", part, 512<<10)
		}
		assert.Less(t, allocated(text(" join")), 4*allocated(text(" word")), name)
	}
}
