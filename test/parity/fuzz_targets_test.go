package parity

import (
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

var (
	fuzzFunc    = regexp.MustCompile(`(?m)^func (Fuzz\w+)\(\w+ \*testing\.F\)`)
	fuzzTargets = regexp.MustCompile(`(?m)^FUZZ_TARGETS\s*=(.*)$`)
)

// fuzzDrift compares the FUZZ_TARGETS words of makefile with the Fuzz
// functions of the *_test.go files under root (directories the go tool
// ignores are skipped) and describes every mismatch.
func fuzzDrift(makefile string, root fs.FS) ([]string, error) {
	declared, err := declaredFuzz(root)
	if err != nil {
		return nil, err
	}
	wired := map[string]bool{}
	if m := fuzzTargets.FindStringSubmatch(strings.ReplaceAll(makefile, "\\\n", " ")); m != nil {
		for _, w := range strings.Fields(m[1]) {
			wired[w] = true
		}
	}
	var drift []string
	for _, d := range slices.Sorted(maps.Keys(declared)) {
		if !wired[d] {
			drift = append(drift, d+" is not in FUZZ_TARGETS")
		}
	}
	for _, w := range slices.Sorted(maps.Keys(wired)) {
		if !declared[w] {
			drift = append(drift, "FUZZ_TARGETS names "+w+", no such Fuzz function")
		}
	}
	return drift, nil
}

// declaredFuzz returns "./<dir>:<FuzzName>" for every Fuzz function under root.
func declaredFuzz(root fs.FS) (map[string]bool, error) {
	out := map[string]bool{}
	err := fs.WalkDir(root, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && p != "." && ignoredDir(d.Name()) {
			return fs.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, err := fs.ReadFile(root, p)
		if err != nil {
			return err
		}
		for _, m := range fuzzFunc.FindAllSubmatch(b, -1) {
			out["./"+path.Dir(p)+":"+string(m[1])] = true
		}
		return nil
	})
	return out, err
}

// ignoredDir reports whether the directory holds no package of the module:
// the go tool skips testdata, "." and "_" names; node_modules is web only.
func ignoredDir(name string) bool {
	return name == "testdata" || name == "node_modules" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
}

// TestFuzzTargetsWired: FUZZ_TARGETS of the Makefile names every Fuzz
// function of the repository and nothing else, so the fuzz job runs them all.
func TestFuzzTargetsWired(t *testing.T) {
	r := repo(t)
	makefile, err := fs.ReadFile(r.FS(), "Makefile")
	if err != nil {
		t.Fatal(err)
	}
	drift, err := fuzzDrift(string(makefile), r.FS())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range drift {
		t.Error(d)
	}
}

func TestFuzzDriftDetectsMismatch(t *testing.T) {
	src := func(body string) *fstest.MapFile { return &fstest.MapFile{Data: []byte("package a\n\n" + body)} }
	tree := fstest.MapFS{
		"a/a_test.go":              src("func FuzzA(f *testing.F) {}\n"),
		"a/b/b_test.go":            src("func FuzzB(f *testing.F) {}\nfunc TestB(t *testing.T) {}\n"),
		"a/testdata/x_test.go":     src("func FuzzIgnored(f *testing.F) {}\n"),
		"node_modules/x/x_test.go": src("func FuzzIgnored(f *testing.F) {}\n"),
		".hidden/x_test.go":        src("func FuzzIgnored(f *testing.F) {}\n"),
		"a/fuzz.go":                src("func FuzzNotATest(f *testing.F) {}\n"),
		"c/c_test.go":              src("// func FuzzComment(f *testing.F)\n"),
	}
	withNew := fstest.MapFS{"d/d_test.go": src("func FuzzD(f *testing.F) {}\n")}
	for k, v := range tree {
		withNew[k] = v
	}
	cases := []struct {
		name, makefile string
		root           fs.FS
		want           []string
	}{
		{"wired", "FUZZ_TARGETS = ./a:FuzzA ./a/b:FuzzB\nfuzz:\n", tree, nil},
		{"wrapped line", "FUZZ_TARGETS = ./a:FuzzA \\\n  ./a/b:FuzzB\n", tree, nil},
		{"target dropped", "FUZZ_TARGETS = ./a:FuzzA\n", tree, []string{"./a/b:FuzzB is not in FUZZ_TARGETS"}},
		{"new fuzz function", "FUZZ_TARGETS = ./a:FuzzA ./a/b:FuzzB\n", withNew, []string{"./d:FuzzD is not in FUZZ_TARGETS"}},
		{"stale target", "FUZZ_TARGETS = ./a:FuzzA ./a/b:FuzzB ./a:FuzzGone\n", tree, []string{"FUZZ_TARGETS names ./a:FuzzGone, no such Fuzz function"}},
		{"no list", "fuzz:\n", tree, []string{"./a/b:FuzzB is not in FUZZ_TARGETS", "./a:FuzzA is not in FUZZ_TARGETS"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := fuzzDrift(c.makefile, c.root)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("drift = %q, want %q", got, c.want)
			}
		})
	}
}
