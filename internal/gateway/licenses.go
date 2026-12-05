package gateway

import (
	"sync/atomic"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/sdk"
)

// Licenses holds the license grants of the last applied snapshot. Before the
// first snapshot, and after one without license, nothing is granted. A nil
// *Licenses grants nothing and ignores snapshots.
type Licenses struct {
	grants atomic.Pointer[map[string]sdk.Grant]
}

// NewLicenses returns Licenses that grant nothing until a snapshot arrives.
func NewLicenses() *Licenses { return &Licenses{} }

// Grant returns the grant of f; zero when f is not granted.
func (l *Licenses) Grant(f sdk.Feature) sdk.Grant {
	if l == nil {
		return sdk.Grant{}
	}
	if m := l.grants.Load(); m != nil {
		return (*m)[string(f)]
	}
	return sdk.Grant{}
}

// Set replaces the grants with those of a snapshot; nil grants nothing. The
// gateway calls it with every snapshot that compiled.
func (l *Licenses) Set(lg *gatewayv1.LicenseGrants) {
	if l == nil {
		return
	}
	m := make(map[string]sdk.Grant, len(lg.GetGrants()))
	for f, g := range lg.GetGrants() {
		m[f] = sdk.Grant{Enforce: g.GetEnforce(), Configure: g.GetConfigure()}
	}
	l.grants.Store(&m)
}
