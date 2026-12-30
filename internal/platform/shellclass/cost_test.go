package shellclass

import (
	"runtime"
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
	cost := func(text string) time.Duration { return took(c, text) }
	for _, name := range []string{"cp", "sed", "awk"} {
		options, names := strings.Repeat(" -m", 8000), strings.Repeat(" a", 8000)
		if both, apart := cost(name+options+names), cost(name+options)+cost(name+names); both > 5*apart {
			t.Errorf("%s: %v for options and names together, %v apart", name, both, apart)
		}
	}
}

// took is the time that analyzing text takes, the best of three.
func took(c *Classifier, text string) time.Duration {
	best := time.Hour
	for range 3 {
		start := time.Now()
		c.Analyze(text, corpusHost, "~")
		best = min(best, time.Since(start))
	}
	return best
}

// Input class "one long word of bytes that may begin a pattern" takes about as long as a word of
// letters: what follows is not searched again for each of them.
func TestLongPatternWordCostsInProportion(t *testing.T) {
	c := mustNew(t)
	const n = 32 << 10
	letters := took(c, "echo "+strings.Repeat("a", n))
	for _, word := range []string{
		strings.Repeat("[", n), strings.Repeat("{", n), strings.Repeat("{", n) + "}", strings.Repeat("{a", n/2) + "}",
		strings.Repeat("{}", n/2), "]" + strings.Repeat("[", n),
	} {
		if cost := took(c, "echo "+word); cost > 40*letters {
			t.Errorf("%.6q… takes %v, letters %v", word, cost, letters)
		}
	}
}

// allocated is the memory in bytes that analyzing text from cwd takes in all.
func allocated(c *Classifier, text, cwd string) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	c.Analyze(text, corpusHost, cwd)
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// Input class "a long folder, set in any way, and many relative paths" takes about as much memory
// as the folder alone and the paths alone together: the folder is not copied for every path.
func TestLongFolderAndManyPathsCostInProportion(t *testing.T) {
	c := mustNew(t)
	long, names := strings.Repeat("a", 16<<10), strings.Repeat(" ./a", 4000)
	cd := "cd /" + long + " && "
	for name, in := range map[string]struct{ head, folder, paths, tail string }{
		"cd":               {"", cd, "cat" + names, ""},
		"cd from home":     {"", "cd ~/" + long + " && ", "cat" + names, ""},
		"second cd":        {"", cd + "cd ./b && ", "cat" + names, ""},
		"many short cd":    {"", "cd /a && " + strings.Repeat("cd ./"+long[:1000]+" && ", 16), "cat" + names, ""},
		"tar -C":           {"tar -c", " -C /" + long, names, ""},
		"find -exec":       {"", cd, "find /b" + strings.Repeat(" -exec cat a \\;", 2000), ""},
		"subshells":        {"", cd, "{ " + strings.Repeat("(cat ./a); ", 2000) + "}", ""},
		"redirections":     {"", cd, "cat" + strings.Repeat(" <./a", 4000), ""},
		"the folder reads": {"", cd, "{ " + strings.Repeat("du; ", 4000) + "}", ""},
		"names in script":  {"", cd, "bash -c 'cat" + names + "'", ""},
		"both in script":   {"bash -c '", cd, "cat" + names, "'"},
		"clause":           {"while ", cd, "cat" + names, "; do b; done"},
	} {
		cost := func(text string) uint64 { return allocated(c, in.head+text+in.tail, "~") }
		if both, apart := cost(in.folder+in.paths), cost(in.folder+" b")+cost(in.paths); both > 2*apart {
			t.Errorf("%s: %d bytes for the folder and the paths together, %d apart", name, both, apart)
		}
	}
	if both, apart := allocated(c, "cat"+names, "/"+long), allocated(c, "cat"+names, "/a"); both > 2*apart {
		t.Errorf("start folder: %d bytes from a long one, %d from a short one", both, apart)
	}
}

// Input class "folder at the longest length of a path" is followed in every way to set it; from a
// longer one relative paths are unknown, also a short one that leaves it by "..", and what does not
// depend on it stays.
func TestLongFolderIsUnknown(t *testing.T) {
	folder := "/" + strings.Repeat("a", maxPathLen-1)
	home := "~/" + strings.Repeat("a", maxPathLen-2)
	for name, in := range map[string]struct{ head, folder, tail, at, over string }{
		"cd":             {"cd ", folder, " && cat ../x /b", "r:/b r:/x", "? r:/b"},
		"out by ..":      {"cd ", folder, " && cat ../etc/x", "r:/etc/x", "?"},
		"two-byte name":  {"cd ", "/" + strings.Repeat("é", maxPathLen/2-1) + "a", " && cat ../x /b", "r:/b r:/x", "? r:/b"},
		"cd from home":   {"cd ", home, " && cat ../x /b", "r:/b r:~/x", "? r:/b"},
		"second cd":      {"cd ", folder, " && cd ../c && cat x", "r:/c/x", "?"},
		"script":         {"cd ", folder, " && bash -c 'cat ../x /b'", "r:/b r:/x", "? r:/b"},
		"cd in script":   {"bash -c 'cd ", folder, " && cat ../x /b'", "r:/b r:/x", "? r:/b"},
		"clause":         {"cd ", folder, " && if a; then cat ../x /b; fi", "r:/b r:/x", "? r:/b"},
		"tar -C":         {"tar -cC ", folder, " ../x /b", "r:/b/** r:/x/**", "? r:/b/**"},
		"itself":         {"cd ", folder, " && pwd", "r:" + folder, "?"},
		"absolute paths": {"cd ", folder, " && cat /b", "r:/b", "r:/b"},
	} {
		c := mustNew(t)
		for text, want := range map[string]string{in.head + in.folder + in.tail: in.at, in.head + in.folder + "a" + in.tail: in.over} {
			if got := summary(c.Analyze(text, corpusHost, "~")); got != sortedTokens(want) {
				t.Errorf("%s, %d bytes: got %.100s, want %.100s", name, len(text), got, want)
			}
		}
	}
	analyzeAll(t, folder, map[string]string{"cat ../x /b": "r:/b r:/x"})
	analyzeAll(t, folder+"a", map[string]string{"cat ../x /b": "? r:/b"})
}

// Input class "folder that is long only as written" is known in every way to set it: what counts
// is its clean form, and a rule on a path in it hits.
func TestFolderWrittenLongIsKnown(t *testing.T) {
	c := mustNew(t)
	deny := []PathRule{{ID: "etc", Globs: []string{"/etc/**"}, Access: AccessAny, Effect: EffectDeny}}
	for _, folder := range []string{
		"/etc/" + strings.Repeat("./", maxPathLen), "/etc" + strings.Repeat("/", maxPathLen+1), strings.Repeat("/a/..", maxPathLen) + "/etc",
	} {
		for _, in := range [][2]string{
			{"cd " + folder + " && cat x", "~"},
			{"cd /b && cd .." + folder + " && cat x", "~"},
			{"cd " + folder + " && bash -c 'cat x'", "~"},
			{"bash -c 'cd " + folder + " && cat x'", "~"},
			{"tar -cC " + folder + " x", "~"},
			{"cat x", folder},
		} {
			a := c.Analyze(in[0], corpusHost, in[1])
			if hits, _ := EvalPaths(deny, a.Paths, a.Unresolved); a.Unresolved || len(hits) != 1 || !strings.HasPrefix(a.Paths[0].Path, "/etc/x") {
				t.Errorf("%.12q… %q from %.12q…: %s, hits %v", in[0], in[0][len(in[0])-min(len(in[0]), 8):], in[1], summary(a), hits)
			}
		}
	}
}
