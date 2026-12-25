package modules

import (
	"context"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// besideConns is how many transactions the approval hooks of all organizations have open
// beside those of their requests.
const besideConns = 2

// beside has the connections for the transactions that approval hooks open beside that of
// the request, whose connection of the pool they hold: were they of the same pool, as many
// requests as it has connections would wait for each other. An organization has one of
// them, so that a vendor that does not answer to it leaves one to others.
type beside struct {
	places *dbx.Places

	mu   sync.Mutex
	pool *pgxpool.Pool // nil: not needed yet
}

// get returns the pool, made like main when it is first needed.
func (b *beside) get(ctx context.Context, main *pgxpool.Pool) (_ *pgxpool.Pool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pool == nil {
		b.pool, err = dbx.SmallPool(ctx, main, besideConns, nil)
	}
	return b.pool, err
}

// Close closes the connections that belong to the host alone, after its last request.
func (h *Host) Close() {
	h.beside.mu.Lock()
	defer h.beside.mu.Unlock()
	if h.beside.pool != nil {
		h.beside.pool.Close()
	}
}

// onPool runs open, which opens a transaction for orgID (uuid.Nil: for none) on the pool
// that it gets: in an approval hook that of beside, else that of the server.
func (m *module) onPool(ctx context.Context, orgID uuid.UUID, open func(*pgxpool.Pool) error) error {
	if !access.InHook(ctx) {
		return open(m.host.cfg.Pool)
	}
	return m.host.beside.places.Do(ctx, []uuid.UUID{orgID}, func() error {
		pool, err := m.host.beside.get(ctx, m.host.cfg.Pool)
		if err != nil {
			return err
		}
		return open(pool)
	})
}
