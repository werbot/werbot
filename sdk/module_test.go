package sdk

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
)

func names(ms []Module) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Name
	}
	return out
}

func TestRegisterRejectsDuplicate(t *testing.T) {
	t.Cleanup(func() { registry = nil })
	Register(Module{Name: "a", Init: func(context.Context, Host) error { return nil }})
	assert.PanicsWithValue(t, `sdk: module "a" already registered`, func() {
		Register(Module{Name: "a", Init: func(context.Context, Host) error { return nil }})
	})
}

func TestModulesSorted(t *testing.T) {
	t.Cleanup(func() { registry = nil })
	noop := func(context.Context, Host) error { return nil }
	Register(Module{Name: "b", Init: noop})
	Register(Module{Name: "a", Init: noop})
	assert.Equal(t, []string{"a", "b"}, names(Modules()))
}

func TestRegisterValidates(t *testing.T) {
	t.Cleanup(func() { registry = nil })
	noop := func(context.Context, Host) error { return nil }
	for _, name := range []string{"", "Bad", "a-b", "1a", "_a", "a_", "a__b", strings.Repeat("a", 32)} {
		assert.PanicsWithValue(t, `sdk: invalid module name "`+name+`"`, func() { Register(Module{Name: name, Init: noop}) }, name)
	}
	for _, name := range []string{"a", "ee_stub", "a1_b2", strings.Repeat("a", 31)} {
		assert.NotPanics(t, func() { Register(Module{Name: name, Init: noop}) }, "positive control: "+name)
	}
	registry = nil
	assert.PanicsWithValue(t, `sdk: module "a" has no Init`, func() { Register(Module{Name: "a"}) })
	assert.PanicsWithValue(t, `sdk: unknown feature "x"`, func() {
		Register(Module{Name: "a", Features: []Feature{FeatureSAML, "x"}, Init: noop})
	})
	assert.Empty(t, Modules(), "nothing registered after a panic")

	Register(Module{Name: strings.Repeat("a", 31), Features: Features(), Init: noop})
	Register(Module{Name: "legacy", Feature: "ee", Init: noop}) // deprecated Feature is not checked
	assert.Len(t, Modules(), 2)
}

func TestFeaturesCopy(t *testing.T) {
	f := Features()
	assert.Len(t, f, 22)
	f[0] = "changed"
	assert.Equal(t, FeatureSAML, Features()[0])
}

func TestFeaturesMSP(t *testing.T) {
	t.Cleanup(func() { registry = nil })
	assert.Contains(t, Features(), Feature("msp"))
	assert.NotPanics(t, func() {
		Register(Module{Name: "msp", Features: []Feature{FeatureMSP}, Init: func(context.Context, Host) error { return nil }})
	})
}

func TestFeaturesIncludeCloud(t *testing.T) {
	t.Cleanup(func() { registry = nil })
	assert.Contains(t, Features(), Feature("cloud"))
	assert.NotPanics(t, func() {
		Register(Module{Name: "c", Features: []Feature{FeatureCloud}, Init: func(context.Context, Host) error { return nil }})
	})
}

func TestRegisterUI(t *testing.T) {
	t.Cleanup(func() { ui = nil })
	assert.Nil(t, UI())
	RegisterUI(fstest.MapFS{})
	assert.NotNil(t, UI())
	assert.PanicsWithValue(t, "sdk: UI already registered", func() { RegisterUI(fstest.MapFS{}) })
}
