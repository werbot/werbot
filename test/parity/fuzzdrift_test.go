package parity_test

import (
	"io/fs"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/werbot/werbot/test/parity"
)

// TestFuzzDriftDetectsMismatch uses FuzzDrift as another module's parity
// tests do (EE).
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
			got, err := parity.FuzzDrift(c.makefile, c.root)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("drift = %q, want %q", got, c.want)
			}
		})
	}
}
