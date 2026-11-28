package mysql

import (
	"bufio"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

func classify(sql string) sqlclass.Result {
	return sqlclass.Classify(sqlclass.MySQL, sql, sqlclass.Options{})
}

// corpusRow is one line of testdata/corpus.txt.
type corpusRow struct {
	line                int
	classes             []shellclass.Class
	tables, writeTables []string
	sql                 string
}

// loadCorpus reads testdata/corpus.txt; blank lines and "#" lines are skipped.
// ponytail: same format and loader as sqlclass/pg; extract a shared test
// helper when a third dialect needs it.
func loadCorpus(tb testing.TB) []corpusRow {
	tb.Helper()
	f, err := os.Open("testdata/corpus.txt")
	if err != nil {
		tb.Fatal(err)
	}
	defer f.Close()
	var rows []corpusRow
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		cols := strings.SplitN(line, " | ", 4)
		if len(cols) != 4 {
			tb.Fatalf("corpus line %d: want 4 columns", n)
		}
		var classes []shellclass.Class
		for _, c := range list(cols[0]) {
			classes = append(classes, shellclass.Class(c))
		}
		slices.Sort(classes)
		rows = append(rows, corpusRow{n, classes, list(cols[1]), list(cols[2]), strings.ReplaceAll(cols[3], `\n`, "\n")})
	}
	if err := sc.Err(); err != nil {
		tb.Fatal(err)
	}
	return rows
}

// list splits a comma-separated corpus column; "-" is the empty list.
func list(col string) []string {
	if col == "-" {
		return nil
	}
	out := strings.Split(col, ", ")
	slices.Sort(out)
	return out
}

func TestClassifyMySQLCorpus(t *testing.T) {
	rows := loadCorpus(t)
	if len(rows) < 80 {
		t.Fatalf("corpus has %d lines, want at least 80", len(rows))
	}
	for _, row := range rows {
		r := classify(row.sql)
		if r.Transient || !slices.Equal(r.Classes, row.classes) ||
			!slices.Equal(r.Tables, row.tables) || !slices.Equal(r.WriteTables, row.writeTables) {
			t.Errorf("corpus line %d %q:\n got %v | %v | %v (transient %v)\nwant %v | %v | %v",
				row.line, row.sql, r.Classes, r.Tables, r.WriteTables, r.Transient, row.classes, row.tables, row.writeTables)
		}
	}
}

func TestClassifyMySQLStatements(t *testing.T) {
	for sql, want := range map[string]int{"": 0, "-- x": 0, "SELECT 1": 1, "SELECT 1; DROP TABLE t": 2} {
		if r := classify(sql); r.Statements != want || r.Transient {
			t.Errorf("%q: %d statements (transient %v), want %d", sql, r.Statements, r.Transient, want)
		}
	}
	if r := classify(""); !slices.Equal(r.Classes, []shellclass.Class{shellclass.Read}) {
		t.Errorf("empty text: classes %v, want [read]", r.Classes)
	}
}
