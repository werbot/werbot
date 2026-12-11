package app

import (
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/session"
)

// moduleRegistries are what the modules add to in Init and the core
// services use: the key store kinds (signing with CA and AS keys) and the
// recording lock hooks (finished recordings, retention).
type moduleRegistries struct {
	KeyStores *keystore.Registry
	Locks     *session.Locks
}

// newModuleRegistries returns empty registries reporting to reg.
func newModuleRegistries(reg *metrics.Registry) moduleRegistries {
	return moduleRegistries{KeyStores: keystore.NewRegistry(reg), Locks: session.NewLocks()}
}
