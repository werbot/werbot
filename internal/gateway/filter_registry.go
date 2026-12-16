package gateway

import (
	"context"
	"slices"

	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// OutputFilter is a module's output filter (sdk.OutputFilter) as the
// pipeline calls it; the module host answers nil, nil from Session while the
// feature is not enforced.
type OutputFilter struct {
	Feature string
	Session func(ctx context.Context, s sdkgw.Session) (sdk.SessionFilter, error)
}

// AddOutputFilter adds f after the filters added before it; a nil Runtime
// ignores it.
func (rt *Runtime) AddOutputFilter(f OutputFilter) {
	if rt == nil {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var all []OutputFilter
	if cur := rt.filterList.Load(); cur != nil {
		all = slices.Clone(*cur)
	}
	all = append(all, f)
	rt.filterList.Store(&all)
}

// filters is the output filters in the order added; nil, without an
// allocation, when there is none.
func (rt *Runtime) filters() []OutputFilter {
	if rt == nil {
		return nil
	}
	if all := rt.filterList.Load(); all != nil {
		return *all
	}
	return nil
}
