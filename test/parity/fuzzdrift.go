// Package parity checks that the repository's docs, tests and build wiring
// agree. FuzzDrift is exported for the parity tests of other modules (EE).
package parity

import (
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
)

var (
	fuzzFunc    = regexp.MustCompile(`(?m)^func (Fuzz\w+)\(\w+ \*testing\.F\)`)
	fuzzTargets = regexp.MustCompile(`(?m)^FUZZ_TARGETS\s*=(.*)$`)
)

// FuzzDrift compares the FUZZ_TARGETS words of makefile with the Fuzz
// functions of the *_test.go files under root (directories the go tool
// ignores are skipped) and describes every mismatch.
func FuzzDrift(makefile string, root fs.FS) ([]string, error) {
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
