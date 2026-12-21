package sitequery_test

import (
	_ "embed"
	"strings"
	"testing"

	"github.com/werbot/werbot/internal/connector/site/sitequery"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

//go:embed testdata/corpus.txt
var corpus string

func FuzzClassify(f *testing.F) {
	for line := range strings.Lines(corpus) {
		f.Add(strings.TrimSuffix(line, "\n"))
	}
	c, ok := sitequery.ForPreset("digitalocean")
	if !ok {
		f.Fatal("no digitalocean preset")
	}
	f.Fuzz(func(t *testing.T, text string) {
		a, b := c.Classify(text, sqlclass.Options{}), c.Classify(text, sqlclass.Options{})
		if len(a.Classes) != 1 || !shellclass.Valid(a.Classes[0]) {
			t.Fatalf("classes %v", a.Classes)
		}
		if a.Classes[0] != b.Classes[0] {
			t.Fatalf("classes differ: %v, %v", a.Classes, b.Classes)
		}
	})
}
