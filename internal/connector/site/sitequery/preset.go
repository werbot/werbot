package sitequery

import (
	"sync"

	"github.com/werbot/werbot/internal/connector/site/presets"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// Dialect is the sqlclass dialect of a "site" resource; Options.Preset names
// its rules.
const Dialect sqlclass.Dialect = "site"

func init() { sqlclass.Register(Dialect, dialect{}) }

type dialect struct{}

// Classify classifies text by the preset of opt; an unknown one is opaque.
func (dialect) Classify(text string, opt sqlclass.Options) sqlclass.Result {
	c, ok := ForPreset(opt.Preset)
	if !ok {
		return results[shellclass.Opaque]
	}
	return c.Classify(text, opt)
}

// classifiers keeps the classifier of each preset asked for.
var classifiers sync.Map // string to *Classifier

// ForPreset is the classifier of the preset name, "" being no preset and so
// no rules; false for an unknown name.
func ForPreset(name string) (*Classifier, bool) {
	if c, ok := classifiers.Load(name); ok {
		return c.(*Classifier), true
	}
	p, ok := presets.Lookup(name)
	if !ok && name != "" {
		return nil, false
	}
	c, err := New(p.PathRules)
	if err != nil {
		return nil, false
	}
	actual, _ := classifiers.LoadOrStore(name, c)
	return actual.(*Classifier), true
}
