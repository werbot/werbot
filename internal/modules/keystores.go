package modules

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

// errKeyStoreUseNotServed answers KeyStoreInUse on a host without the core
// check: no store counts as unused.
var errKeyStoreUseNotServed = errors.New("sdk: key store use not served")

// AddKeyStore adds ks, of a feature of the module, to the key store
// registry behind the grant of that feature.
func (m *module) AddKeyStore(ks sdk.KeyStore) {
	m.mustInit("AddKeyStore")
	if ks == nil {
		panic("sdk: nil key store")
	}
	f := ks.Feature()
	if !slices.Contains(m.m.Features, f) {
		panic(fmt.Sprintf("sdk: key store feature %q not in module %q", f, m.m.Name))
	}
	grant := func() (enforce, configure bool) {
		g := m.License(f)
		return g.Enforce, g.Configure
	}
	if err := m.host.cfg.KeyStores.Add(ks, grant); err != nil {
		panic(err.Error())
	}
}

func (m *module) KeyStoreInUse(ctx context.Context, orgID uuid.UUID, kind string) (bool, error) {
	if m.host.cfg.KeyStoreInUse == nil {
		return false, errKeyStoreUseNotServed
	}
	return m.host.cfg.KeyStoreInUse(ctx, orgID, kind)
}
