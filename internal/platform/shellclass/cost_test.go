package shellclass

import (
	"strings"
	"testing"
	"time"
)

func nestedClauses(n int, head, text, tail string) string {
	return strings.Repeat(head, n) + text + strings.Repeat(tail, n)
}

// Input class "clauses inside each other, some with a cd in every clause" takes work in proportion
// to the length: twice the depth may not cost much more than twice the work.
func TestNestedClausesCostInProportion(t *testing.T) {
	c := mustNew(t)
	for _, in := range [][2]string{
		{"if cd /a; then ", "; fi"},
		{"while cd /a; do ", "; done"},
		{"for x in a; do cd /a; ", "; done"},
		{"case a in a) cd /a; ", ";; esac"},
		{"if a; then ", "; cd /a; fi"},
	} {
		cost := func(n int) float64 {
			text := nestedClauses(n, in[0], "b", in[1])
			return testing.AllocsPerRun(1, func() { c.Analyze(text, corpusHost, "~") })
		}
		if one, two := cost(500), cost(1000); two > 2.5*one {
			t.Errorf("%q: %.0f allocations for 500 clauses, %.0f for 1000", in[0], one, two)
		}
	}
}

// Input class "relative path inside nested clauses" is followed down to maxClauses and
// unresolved below; an absolute path stays found at any depth.
func TestNestedClausesKeepTheFolderToTheLimit(t *testing.T) {
	at := func(n int) string { return nestedClauses(n, "if true; then ", "cat a /b", "; fi") }
	analyzeAll(t, "~", map[string]string{
		at(maxClauses):     "r:/b r:~/a",
		at(maxClauses + 1): "? r:/b",
		at(500):            "? r:/b",
	})
}

// Input class "many options and many names" takes about as long as the options alone and the
// names alone together. Every time is the best of three and of a like length, so other work
// on the host slows both sides.
func TestManyOptionsAndNamesCostInProportion(t *testing.T) {
	c := mustNew(t)
	cost := func(text string) time.Duration {
		best := time.Hour
		for range 3 {
			start := time.Now()
			c.Analyze(text, corpusHost, "~")
			best = min(best, time.Since(start))
		}
		return best
	}
	for _, name := range []string{"cp", "sed", "awk"} {
		options, names := strings.Repeat(" -m", 8000), strings.Repeat(" a", 8000)
		if both, apart := cost(name+options+names), cost(name+options)+cost(name+names); both > 5*apart {
			t.Errorf("%s: %v for options and names together, %v apart", name, both, apart)
		}
	}
}
