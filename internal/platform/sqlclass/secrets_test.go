package sqlclass

import (
	"slices"
	"strings"
	"testing"

	"github.com/werbot/werbot/internal/platform/shellclass"
)

// worstGlobs are the saved globs that cost most: a star, then a long part
// that every position of a name is compared with.
var worstGlobs = slices.Repeat([]string{"*" + strings.Repeat("a", 249)}, maxGlobs) // 16 000 bytes

// names are n names of size bytes that no glob of worstGlobs matches.
func names(n, size int) []string { return slices.Repeat([]string{strings.Repeat("b", size)}, n) }

// A request is matched while the bytes of all its names times the bytes of
// all globs are at most maxSecretWork; above, it reads secrets, whether the
// bytes are one long name or many short ones, read or written.
func TestSecretsWorkBound(t *testing.T) {
	const most = maxSecretWork / 16_000 // bytes of names at the bound
	db := strings.Repeat("d", 99)
	join := func(db, table string) string { return db + "." + table }
	for name, tc := range map[string]struct {
		tables, writes []string
		db             string
		want           bool
	}{
		"one long name at the bound": {tables: names(1, most)},
		"one long name above":        {tables: names(1, most+1), want: true},
		"short names at the bound":   {tables: names(most/100, 100)},
		"short names above":          {tables: names(most/100+1, 100), want: true},
		"written names above":        {writes: names(most/100+1, 100), want: true},
		"both lists at the bound":    {tables: names(most/200, 100), writes: names(most/200, 100)},
		"both lists above":           {tables: names(most/200, 100), writes: names(most/200+1, 100), want: true},
		// a qualified name is matched twice: 100 bytes, and 99 + 1 + 100
		"qualified names below": {tables: names(most/300, 100), db: db},
		"qualified names above": {tables: names(most/300+1, 100), db: db, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := TouchesSecret(tc.tables, tc.writes, worstGlobs, tc.db, join); got != tc.want {
				t.Fatalf("TouchesSecret = %v, want %v", got, tc.want)
			}
			if tc.db != "" {
				return
			}
			r := Result{Classes: []shellclass.Class{shellclass.Read}, Tables: tc.tables, WriteTables: tc.writes}
			if got := slices.Contains(MarkSecrets(r, worstGlobs).Classes, shellclass.Secrets); got != tc.want {
				t.Fatalf("MarkSecrets marks %v, want %v", got, tc.want)
			}
		})
	}
	if TouchesSecret(names(1, MaxText), nil, nil, "", nil) {
		t.Fatal("no globs: nothing is secret")
	}
}

// Below the bound a name is matched as it is, and as "<db>.<name>" with a db.
func TestTouchesSecret(t *testing.T) {
	join := func(db, table string) string { return db + "." + table }
	globs := []string{"app.salaries"}
	for _, tc := range []struct {
		table, db string
		want      bool
	}{
		{"app.salaries", "", true}, {"app.salaries", "other", true}, {"salaries", "app", true},
		{"salaries", "", false}, {"salaries", "other", false}, {"*", "", true},
	} {
		if got := TouchesSecret([]string{"x", tc.table}, nil, globs, tc.db, join); got != tc.want {
			t.Errorf("read %q in %q: got %v, want %v", tc.table, tc.db, got, tc.want)
		}
		if got := TouchesSecret(nil, []string{"x", tc.table}, globs, tc.db, join); got != tc.want {
			t.Errorf("write %q in %q: got %v, want %v", tc.table, tc.db, got, tc.want)
		}
	}
}

// BenchmarkSecretTables is the check of every operation on the hot path: an
// ordinary request, and the dearest one that is still matched.
func BenchmarkSecretTables(b *testing.B) {
	qualified := func(string, string) string { return "app.public.orders" }
	for name, bc := range map[string]struct {
		tables, globs []string
		db            string
	}{
		"ordinary": {[]string{"public.orders", "public.users"}, []string{"billing.*", "*.tokens", "hr.salaries"}, "app"},
		"bound":    {names(1, maxSecretWork/16_000), worstGlobs, ""},
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if TouchesSecret(bc.tables, nil, bc.globs, bc.db, qualified) {
					b.Fatal("matched")
				}
			}
		})
	}
}
