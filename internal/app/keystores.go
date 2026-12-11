package app

import (
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// moduleRegistries are what the modules add to in Init and the core
// services use: the key store kinds (signing with CA and AS keys).
type moduleRegistries struct {
	KeyStores *keystore.Registry
}

// newModuleRegistries returns empty registries reporting to reg.
func newModuleRegistries(reg *metrics.Registry) moduleRegistries {
	return moduleRegistries{KeyStores: keystore.NewRegistry(reg)}
}
