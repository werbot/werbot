package modules

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/tenancy"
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
	purges  []purgeHook      // OnOrgPurge, in the order added
}

var _ sdk.Host = (*module)(nil)

// mustInit panics unless the module's Init is running.
func (m *module) mustInit(method string) {
	if !m.initing.Load() {
		panic("sdk: " + method + " called outside Init")
	}
}

// grant is the module grant of the installation; orgGrant is that of an
// organization.
func (m *module) grant() sdk.Grant { return grantOf(m.m, m.License) }

// grantOf is the grant of mod under license: the OR of the grants of its
// features (Features and the deprecated Feature); none means always granted.
// The host asks it for Enforce and Configure only, so it drops PlanUnknown.
func grantOf(mod sdk.Module, license func(sdk.Feature) sdk.Grant) sdk.Grant {
	features := featuresOf(mod)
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

// featuresOf are the features that gate mod: Features and the deprecated
// Feature.
func featuresOf(mod sdk.Module) []sdk.Feature {
	if legacy := mod.Feature; legacy != "" { //nolint:staticcheck // the deprecated Feature still gates its module
		return append(slices.Clip(mod.Features), sdk.Feature(legacy))
	}
	return mod.Features
}

func (m *module) DB() *pgxpool.Pool { return m.host.cfg.Pool }

// InOrg runs fn as werbot_app in orgID, as the user of the principal of ctx
// (none: no user).
func (m *module) InOrg(ctx context.Context, orgID uuid.UUID, fn func(pgx.Tx) error) error {
	p, _ := principal.From(ctx)
	return m.onPool(ctx, orgID, func(pool *pgxpool.Pool) error { return dbx.InOrg(ctx, pool, orgID, p.UserID, fn) })
}

// InOrgReadOnly is InOrg in a read-only repeatable-read transaction.
func (m *module) InOrgReadOnly(ctx context.Context, orgID uuid.UUID, fn func(pgx.Tx) error) error {
	p, _ := principal.From(ctx)
	return m.onPool(ctx, orgID, func(pool *pgxpool.Pool) error { return dbx.InOrgReadOnly(ctx, pool, orgID, p.UserID, fn) })
}

// systemWhy is the part of a module's System reason after "module:<Name>:".
var systemWhy = regexp.MustCompile(`^[a-z_]{1,32}$`)

// System runs fn as werbot_system under dbx.ReasonModule after it checks
// and logs the module's own reason.
func (m *module) System(ctx context.Context, reason string, fn func(pgx.Tx) error) error {
	why, ok := strings.CutPrefix(reason, "module:"+m.m.Name+":")
	if !ok || !systemWhy.MatchString(why) {
		return fmt.Errorf("sdk: invalid System reason %q", reason)
	}
	m.logger.Debug("db system tx", "reason", reason)
	return m.onPool(ctx, uuid.Nil, func(pool *pgxpool.Pool) error { return dbx.System(ctx, pool, dbx.ReasonModule, fn) })
}

// WithOrg is tenancy.WithOrg: the organization of the Host services that
// take neither a tx nor an organization.
func (m *module) WithOrg(ctx context.Context, orgID uuid.UUID) context.Context {
	return tenancy.WithOrg(ctx, orgID)
}

func (m *module) Held() bool { return m.host.cfg.Held != nil && m.host.cfg.Held() }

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
