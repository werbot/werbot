package shellclass

import (
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
)

// levels are the ways one text goes deep: what opens a level and what closes it.
var levels = map[string][4]string{
	"brackets in arithmetic": {"echo $((", "(", ")", "))"},
	"signs in arithmetic":    {"echo $((", "- ", "", "1))"},
	"powers":                 {"echo $((", "1**", "", "1))"},
	"assignments":            {"echo $((", "a=", "", "1))"},
	"choices":                {"echo $((", "1?1:", "", "1))"},
	"terms":                  {"echo $((", "1+", "", "1))"},
	"indexes":                {"echo $((", "a[", "]", "))"},
	"substitutions":          {"", "$(", ")", " # c"},
	"processes":              {"cat ", "<(cat ", ")", ""},
	"defaults":               {"echo ", "${a:-", "}", ""},
	"quoted defaults":        {"echo ", `"${a:-`, `}"`, ""},
	"arithmetic command":     {"", "(", ")", ""},
	"subshells":              {"", "( ", ")", ""},
	"groups":                 {"", "{ ", ";}", ""},
	"conditions":             {"", "if ", ";then b;fi", ""},
	"functions":              {"", "f()", "", "{ a;}"},
	"brackets in a test":     {"[[ ", "( ", " )", " ]]"},
	"negations in a test":    {"[[ ", "! ", "", "a ]]"},
	"pipes":                  {"", "a|", "", "a # c"},
	"and":                    {"", "a&&", "", "a"},
	"or":                     {"", "a||", "", "a # c"},
	"arrays":                 {"a=(", "$(a=(", "))", ")"},
}

// deepText is n levels of l around "a", at most as many as a command may hold for n = 0.
func deepText(l [4]string, n int) string {
	most := (maxCommand - len(l[0]) - len(l[3]) - 1) / (len(l[1]) + len(l[2]))
	if n == 0 {
		n = most
	}
	inner := map[bool]string{true: "a"}[l[2] != ""]
	return l[0] + strings.Repeat(l[1], n) + inner + strings.Repeat(l[2], n) + l[3]
}

// Input class "text just under 64 KiB of levels inside each other": the stack of the check stays
// small, and the text is opaque with an unknown path. Without the collector the stack does not
// shrink, so what it took is seen at the end.
func TestDeepTextTakesLittleStack(t *testing.T) {
	c := mustNew(t)
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	for name, l := range levels {
		text := deepText(l, 0)
		done := make(chan Analysis)
		var took uint64
		go func() {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			a := c.Analyze(text, corpusHost, "~")
			runtime.ReadMemStats(&after)
			took = after.StackInuse - min(before.StackInuse, after.StackInuse)
			done <- a
		}()
		a := <-done
		if took > 20<<20 {
			t.Errorf("%s: %d bytes take %d MiB of stack", name, len(text), took>>20)
		}
		if !a.Unresolved || !slices.Contains(a.Classes, Opaque) {
			t.Errorf("%s: classes %v, unresolved %v", name, a.Classes, a.Unresolved)
		}
		runtime.GC()
	}
}

// Input class "deeper than any script, but within the bounds": the answer is as before.
func TestDepthWithinTheBounds(t *testing.T) {
	analyzeAll(t, "~", map[string]string{
		"cat /b && " + strings.Repeat("a && ", 1500) + "cat /c":                         "r:/b r:/c",
		strings.Repeat("a | ", 1500) + "cat /c":                                         "r:/c",
		strings.Repeat("( ", 400) + "cat /c" + strings.Repeat(")", 400):                 "r:/c",
		nestedClauses(500, "if true; then ", "cat /c", "; fi"):                          "r:/c",
		"cat /c $((" + strings.Repeat("(", 300) + "1" + strings.Repeat(")", 300) + "))": "? r:/c",
	})
}
