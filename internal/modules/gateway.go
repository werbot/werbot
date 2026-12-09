package modules

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"

	"connectrpc.com/connect"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// gatewayHost is the sdk.GatewayHost of one module on a gateway.
type gatewayHost struct {
	m       sdk.Module
	lic     *gateway.Licenses
	rt      *gateway.Runtime
	logger  *slog.Logger
	reg     *metrics.Registry
	initing atomic.Bool // only while InitGateway runs
}

func (g *gatewayHost) License(f sdk.Feature) sdk.Grant { return g.lic.Grant(f) }
func (g *gatewayHost) Logger() *slog.Logger            { return g.logger }
func (g *gatewayHost) Metrics() sdk.Metrics            { return registry{g.reg} }
func (g *gatewayHost) SnapshotPart(name string) []byte { return g.rt.SnapshotPart(name) }
func (g *gatewayHost) Call(ctx context.Context, method string, req []byte) ([]byte, error) {
	return g.rt.Call(ctx, method, req)
}
func (g *gatewayHost) Report(ctx context.Context, method string, req []byte) error {
	if !grantOf(g.m, g.lic.Grant).Enforce { // not licensed: nothing is stored
		return connect.NewError(connect.CodePermissionDenied, errNotLicensed)
	}
	return g.rt.Report(ctx, method, req)
}
func (g *gatewayHost) OnSnapshot(fn func(context.Context) error) {
	if !g.initing.Load() {
		panic("sdk: OnSnapshot called outside InitGateway")
	}
	g.rt.OnSnapshot(g.m.Name, func(ctx context.Context) error {
		if !grantOf(g.m, g.lic.Grant).Enforce { // not licensed: no module hook runs
			return nil
		}
		return fn(ctx)
	})
}

// AddCredentialIssuer adds ci to the pipeline (issuerOf).
func (g *gatewayHost) AddCredentialIssuer(ci sdk.CredentialIssuer) {
	if !g.initing.Load() {
		panic("sdk: AddCredentialIssuer called outside InitGateway")
	}
	if f := ci.Feature(); !slices.Contains(g.m.Features, f) {
		panic(fmt.Sprintf("sdk: credential issuer feature %q not in module %q", f, g.m.Name))
	}
	g.rt.AddIssuer(issuerOf(ci, g.lic.Grant))
}

// issuerOf is ci as the pipeline calls it: it applies only while
// ci.Feature() is enforced by grant.
func issuerOf(ci sdk.CredentialIssuer, grant func(sdk.Feature) sdk.Grant) gateway.Issuer {
	f := ci.Feature()
	return gateway.Issuer{Feature: string(f), Types: ci.Types(), Issue: ci.Issue,
		Applies: func(r sdkgw.Resource) bool { return grant(f).Enforce && ci.Applies(r) }}
}

// InitGateway runs InitGateway of every module that has one, by Name, and
// returns their names for the heartbeat. Grants come from lic, which holds
// those of the last snapshot; parts and snapshot callbacks go through rt.
// The first error stops it: `module "<name>": init gateway: <err>`.
func InitGateway(ctx context.Context, mods []sdk.Module, lic *gateway.Licenses, rt *gateway.Runtime, logger *slog.Logger,
	reg *metrics.Registry) ([]string, error) {
	var names []string
	for _, m := range byName(mods) {
		if m.InitGateway == nil {
			continue
		}
		h := &gatewayHost{m: m, lic: lic, rt: rt, logger: logger.With("module", m.Name), reg: reg}
		h.initing.Store(true)
		err := m.InitGateway(ctx, h)
		h.initing.Store(false)
		if err != nil {
			return nil, fmt.Errorf("module %q: init gateway: %w", m.Name, err)
		}
		names = append(names, m.Name)
	}
	return names, nil
}
