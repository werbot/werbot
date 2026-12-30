package parity

import (
	"io/fs"
	"testing"
)

// TestFuzzTargetsWired: FUZZ_TARGETS of the Makefile names every Fuzz
// function of the repository and nothing else, so the fuzz job runs them all.
func TestFuzzTargetsWired(t *testing.T) {
	r := repo(t)
	makefile, err := fs.ReadFile(r.FS(), "Makefile")
	if err != nil {
		t.Fatal(err)
	}
	drift, err := FuzzDrift(string(makefile), r.FS())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range drift {
		t.Error(d)
	}
}
