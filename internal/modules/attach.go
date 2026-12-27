package modules

import (
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

// Attach hands client the jobs that the modules queue; Start does it too. A server
// that starts the background work later calls it first, so that requests can queue
// jobs meanwhile. client need not have started.
func (h *Host) Attach(client *river.Client[pgx.Tx]) {
	for _, m := range h.mods {
		m.bg.client.Store(client)
	}
}
