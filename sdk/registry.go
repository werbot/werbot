package sdk

import (
	"context"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Module is a unit of functionality the core initializes at server start.
type Module struct {
	Name string // ^[a-z](_?[a-z0-9])*$, at most 31 bytes, unique
	// Deprecated: use Features. A non-empty Feature joins the module grant
	// like one more entry of Features; it is not checked against Features().
	Feature string
	// Features gate the module: its grant is the OR of their grants. Empty
	// (and no Feature) means an OSS module, always granted.
	Features []Feature
	// Migrations holds a migrations/ directory of goose SQL files, applied
	// with the version table goose_db_version_ee_<Name>; nil means none.
	Migrations fs.FS
	// Workers is MaxWorkers of the module queue ee_<Name>; 0 means 2.
	Workers int
	// MailTemplates are registered as "<Name>.<key>" for Host.Mail.
	MailTemplates map[string]MailTemplate
	Init          func(ctx context.Context, h Host) error // not nil
	// InitGateway runs on gateways; nil means a server-only module. Its ctx
	// lives until the gateway stops, so background work the module starts
	// there may run on it (the Enterprise dyncreds sweeper does).
	InitGateway func(ctx context.Context, h GatewayHost) error
}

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
