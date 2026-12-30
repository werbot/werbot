package modules

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/sdk"
)

// errKeyStoreUseNotServed answers KeyStoreInUse on a host without the core
// check: no store counts as unused.
var errKeyStoreUseNotServed = errors.New("sdk: key store use not served")

// AddKeyStore adds ks, of a feature of the module, to the key store
// registry behind the grants of that feature: of an organization for its keys,
// of the installation for the key of the authorization server.
func (m *module) AddKeyStore(ks sdk.KeyStore) {
	m.mustInit("AddKeyStore")
	if ks == nil {
		panic("sdk: nil key store")
	}
	f := ks.Feature()
	if !slices.Contains(m.m.Features, f) {
		panic(fmt.Sprintf("sdk: key store feature %q not in module %q", f, m.m.Name))
	}
	pair := func(g sdk.Grant) (enforce, configure bool) { return g.Enforce, g.Configure }
	if err := m.host.cfg.KeyStores.Add(ks, keystore.Grants{
		Org: func(ctx context.Context, orgID uuid.UUID) (enforce, configure bool) {
			return pair(m.Grant(ctx, orgID, f))
		},
		License: func() (enforce, configure bool) { return pair(m.License(f)) },
	}); err != nil {
		panic(err.Error())
	}
}

func (m *module) KeyStoreInUse(ctx context.Context, orgID uuid.UUID, kind string) (bool, error) {
	if m.host.cfg.KeyStoreInUse == nil {
		return false, errKeyStoreUseNotServed
	}
	return m.host.cfg.KeyStoreInUse(ctx, orgID, kind)
}
