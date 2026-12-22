package sdk

import (
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"sync"
)

var (
	mu       sync.Mutex
	registry []Module
	ui       fs.FS
)

// moduleName keeps ee_<Name> a valid River queue name: no double or
// trailing underscore. Names are at most 31 bytes.
var moduleName = regexp.MustCompile(`^[a-z](?:_?[a-z0-9])*$`)

// Register adds m to the registry, normally from an init func. It panics on
// an invalid Name, a nil Init, a feature outside Features() or a Name that is
// already registered.
func Register(m Module) {
	if len(m.Name) > 31 || !moduleName.MatchString(m.Name) {
		panic(`sdk: invalid module name "` + m.Name + `"`)
	}
	if m.Init == nil {
		panic(`sdk: module "` + m.Name + `" has no Init`)
	}
	for _, f := range m.Features {
		if !slices.Contains(features, f) {
			panic(`sdk: unknown feature "` + string(f) + `"`)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if slices.ContainsFunc(registry, func(r Module) bool { return r.Name == m.Name }) {
		panic(`sdk: module "` + m.Name + `" already registered`)
	}
	registry = append(registry, m)
}

// Modules returns a copy of the registered modules sorted by Name.
func Modules() []Module {
	mu.Lock()
	defer mu.Unlock()
	out := slices.Clone(registry)
	slices.SortFunc(out, func(a, b Module) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// RegisterUI sets the web UI build the server embeds instead of the core one,
// normally from an init func. It panics when a UI is already registered.
func RegisterUI(fsys fs.FS) {
	mu.Lock()
	defer mu.Unlock()
	if ui != nil {
		panic("sdk: UI already registered")
	}
	ui = fsys
}

// UI returns the registered web UI build, or nil.
func UI() fs.FS {
	mu.Lock()
	defer mu.Unlock()
	return ui
}
