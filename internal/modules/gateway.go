package modules

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
)

// gatewayHost is the sdk.GatewayHost of one module on a gateway.
type gatewayHost struct {
	lic    *gateway.Licenses
	logger *slog.Logger
	reg    *metrics.Registry
}

func (g gatewayHost) License(f sdk.Feature) sdk.Grant { return g.lic.Grant(f) }
func (g gatewayHost) Logger() *slog.Logger            { return g.logger }
func (g gatewayHost) Metrics() sdk.Metrics            { return registry{g.reg} }

// InitGateway runs InitGateway of every module that has one, by Name, and
// returns their names for the heartbeat. Grants come from lic, which holds
// those of the last snapshot. The first error stops it:
// `module "<name>": init gateway: <err>`.
func InitGateway(ctx context.Context, mods []sdk.Module, lic *gateway.Licenses, logger *slog.Logger, reg *metrics.Registry) ([]string, error) {
	var names []string
	for _, m := range slices.SortedFunc(slices.Values(mods), func(a, b sdk.Module) int { return strings.Compare(a.Name, b.Name) }) {
		if m.InitGateway == nil {
			continue
		}
		if err := m.InitGateway(ctx, gatewayHost{lic: lic, logger: logger.With("module", m.Name), reg: reg}); err != nil {
			return nil, fmt.Errorf("module %q: init gateway: %w", m.Name, err)
		}
		names = append(names, m.Name)
	}
	return names, nil
}
