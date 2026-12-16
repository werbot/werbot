package modules

import (
	"context"
	"log/slog"
	"slices"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/sdk"
)

// module is the sdk.Host of one module.
type module struct {
	sdk.Implemented
	host    *Host
	m       sdk.Module
	logger  *slog.Logger
	initing atomic.Bool // only while m.Init runs
	initErr error       // the first refused registration of Init
	bg      background
	part    sdk.SnapshotPart // AddSnapshotPart; nil: none
	reqs    []sdk.SessionRequirement
	maskers []sdk.TextMasker // AddTextMasker, in the order added
}

var _ sdk.Host = (*module)(nil)

// mustInit panics unless the module's Init is running.
func (m *module) mustInit(method string) {
	if !m.initing.Load() {
		panic("sdk: " + method + " called outside Init")
	}
}

// grant is the module grant on the server.
func (m *module) grant() sdk.Grant { return grantOf(m.m, m.License) }

// grantOf is the grant of mod under license: the OR of the grants of its
// features (Features and the deprecated Feature); none means always granted.
func grantOf(mod sdk.Module, license func(sdk.Feature) sdk.Grant) sdk.Grant {
	features := mod.Features
	if legacy := mod.Feature; legacy != "" { //nolint:staticcheck // the deprecated Feature still gates its module
		features = append(slices.Clip(features), sdk.Feature(legacy))
	}
	if len(features) == 0 {
		return sdk.Grant{Enforce: true, Configure: true}
	}
	var g sdk.Grant
	for _, f := range features {
		x := license(f)
		g.Enforce, g.Configure = g.Enforce || x.Enforce, g.Configure || x.Configure
	}
	return g
}

func (m *module) DB() *pgxpool.Pool { return m.host.cfg.Pool }

func (m *module) License(f sdk.Feature) sdk.Grant {
	enforce, configure := m.host.cfg.Grant(string(f))
	return sdk.Grant{Enforce: enforce, Configure: configure}
}

// Entitled is the deprecated License(f).Enforce.
func (m *module) Entitled(feature string) bool { return m.License(sdk.Feature(feature)).Enforce }

// Subscribe registers fn, which runs only while the module is granted.
func (m *module) Subscribe(channel string, fn func(ctx context.Context, payload string)) {
	m.mustInit("Subscribe")
	if fn == nil {
		panic(`sdk: nil handler for channel "` + channel + `"`)
	}
	m.host.cfg.Subscribe(m.m.Name, channel, func(ctx context.Context, payload string) {
		if m.grant().Enforce {
			fn(ctx, payload)
		}
	})
}

func (m *module) Logger() *slog.Logger { return m.logger }
