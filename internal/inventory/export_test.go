package inventory

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PickGateway runs pickGateway of an ssh resource without an explicit pool in tx.
func PickGateway(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) (*uuid.UUID, error) {
	return pickGateway(ctx, newStore(tx), orgID, "ssh", nil)
}

// Hourly is due of a new hourly.
func Hourly() func(uuid.UUID, time.Time) bool { return new(hourly).due }

// GCSchedule is the gateway.gc schedule.
var GCSchedule = gcSchedule

// ParseAppsCert is parseAppsCert.
var ParseAppsCert = parseAppsCert

// NotFound is notFound.
var NotFound = notFound

// SetPortion sets how many sessions g clears at once.
func (g *Gateways) SetPortion(n int32) { g.portion = n }
