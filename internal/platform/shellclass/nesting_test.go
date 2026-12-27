package shellclass

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// nestings are the ways to put one command inside another: what stands before and behind it.
var nestings = map[string][2]string{
	"if":                {"if a; then ", "; fi"},
	"condition of if":   {"if ", "; then b; fi"},
	"else":              {"if a; then b; else ", "; fi"},
	"elif":              {"if a; then b; elif c; then ", "; fi"},
	"while":             {"while a; do ", "; done"},
	"while condition":   {"while ", "; do b; done"},
	"until":             {"until a; do ", "; done"},
	"for":               {"for x in a; do ", "; done"},
	"words of for":      {"for x in $(", "); do b; done"},
	"for with numbers":  {"for ((i = 0; i < 1; i++)); do ", "; done"},
	"select":            {"select x in a; do ", "; done"},
	"case":              {"case a in a) ", ";; esac"},
	"word of case":      {"case $(", ") in a) b ;; esac"},
	"pattern of case":   {"case a in $(", ")) b ;; esac"},
	"arithmetic":        {"(($(", ")))"},
	"test in brackets":  {"[[ -n $(", ") ]]"},
	"subshell":          {"(", ")"},
	"group":             {"{ ", "; }"},
	"function":          {"f() { ", "; }"},
	"and":               {"a && { ", "; }"},
	"or":                {"a || { ", "; }"},
	"and, or":           {"a && b || { ", "; } && c"},
	"pipe":              {"a | { ", "; } | b"},
	"background":        {"{ ", "; } & b"},
	"negation":          {"! { ", "; }"},
	"substitution":      {"echo $(", ")"},
	"quoted":            {"echo \"$(", ")\""},
	"process":           {"cat <(", ")"},
	"redirection":       {"a > $(", ")"},
	"assignment":        {"a=$(", ")"},
	"default":           {"echo ${x:-$(", ")}"},
	"calculation":       {"echo $((1 + $(", ")))"},
	"time":              {"time { ", "; }"},
	"substitution, if":  {"if a; then echo $(", "); fi"},
	"group with a tail": {"{ ", "; cd /c; }"},
	"if with a tail":    {"if a; then ", "; cd /c; fi"},
}

// folders are the commands in front of the inner one that change the folder; every
// second level takes the other one.
var folders = map[string][2]string{
	"no change":          {"", ""},
	"absolute, and":      {"cd /a && ", "cd /b && "},
	"absolute, next":     {"cd /a; ", "cd /b; "},
	"absolute, or":       {"cd /a || ", "cd /b || "},
	"relative":           {"cd ./a && ", "cd ../b && "},
	"of a value":         {"cd \"$x\" && ", "cd /b && "},
	"in every other one": {"cd /a && ", ""},
}

func nestIn(n int, shape, folder [2]string) string {
	var head, tail strings.Builder
	for i := range n {
		head.WriteString(shape[0] + folder[i%2])
		tail.WriteString(shape[1])
	}
	return head.String() + "cat x" + tail.String()
}

// checkGrowth compares the work, counted in allocations, of texts that grow. Work that
// doubles with a level outgrows twice the square of the length at once; the step over
// maxClauses, below which every clause around is walked again, stays under it.
func checkGrowth(t *testing.T, c *Classifier, texts []string) {
	t.Helper()
	var last float64
	for i, text := range texts {
		done := make(chan float64, 1)
		go func() { done <- testing.AllocsPerRun(1, func() { c.Analyze(text, corpusHost, "~") }) }()
		var work float64
		select {
		case work = <-done:
		case <-time.After(20 * time.Second):
			t.Fatalf("no end after 20 s: %.200q", text)
		}
		if i > 0 {
			growth := float64(len(text)) / float64(len(texts[i-1]))
			if work > 2*growth*growth*last {
				t.Errorf("%d bytes: %.0f allocations, %d bytes: %.0f: %.200q", len(texts[i-1]), last, len(text), work, text)
				return
			}
		}
		last = work
	}
}

// Input class "a command inside 5, 10, 20 and 40 others of the same kind, with and without a
// change of the folder in front of it": no kind may double the work with a level.
func TestNestingDoesNotDoubleTheWork(t *testing.T) {
	c := mustNew(t)
	for name, shape := range nestings {
		for change, folder := range folders {
			t.Run(name+"/"+change, func(t *testing.T) {
				var texts []string
				for _, n := range []int{5, 10, 20, 40} {
					texts = append(texts, nestIn(n, shape, folder))
				}
				checkGrowth(t, c, texts)
			})
		}
	}
}

// Input class "a kind whose quotes grow with a level": back quotes and a script in an argument.
func TestQuotedNestingDoesNotDoubleTheWork(t *testing.T) {
	c := mustNew(t)
	backQuotes := func(s string) string {
		return "echo `" + strings.NewReplacer("\\", "\\\\", "`", "\\`").Replace(s) + "`"
	}
	for name, wrap := range map[string]func(string) string{
		"back quotes": backQuotes,
		"back quotes in a clause": func(s string) string {
			return "while a; do cd /a && " + backQuotes(s) + "; cd /b; done"
		},
		"script":             func(s string) string { return "bash -c " + quote(s) },
		"script in a clause": func(s string) string { return "while a; do cd /a && bash -c " + quote(s) + "; cd /b; done" },
	} {
		t.Run(name, func(t *testing.T) {
			text, texts := "cat x", []string(nil)
			for range 7 {
				text = wrap(text)
				texts = append(texts, text)
			}
			checkGrowth(t, c, texts)
		})
	}
}

// Input class "command inside a clause that is not followed again": its classes and its absolute
// path stay, its relative path is unknown.
func TestNestedClauseKeepsWhatItHolds(t *testing.T) {
	c := mustNew(t)
	for name, shape := range nestings {
		for change, folder := range folders {
			text := strings.Replace(nestIn(3, shape, folder), "cat x", "rm /srv/x", 1)
			got := c.Analyze(text, corpusHost, "~")
			if !slices.Contains(got.Classes, Write) && !slices.Contains(got.Classes, Opaque) {
				t.Errorf("%s, %s: classes %v of %q", name, change, got.Classes, text)
			}
			if !slices.ContainsFunc(got.Paths, func(r PathRef) bool { return r.Path == "/srv/x" }) && !got.Unresolved {
				t.Errorf("%s, %s: paths %v of %q", name, change, got.Paths, text)
			}
		}
	}
	analyzeAll(t, "~", map[string]string{
		"while a; do cd /b && if c; then cat x /d; fi; done":      "? r:/d",
		"while a; do cd /b && { cat x /d; }; done":                "r:/b/x r:/d",
		"cd ./y; while a; do cd /b && if c; then cat x; fi; done": "r:/b/x",
	})
}
