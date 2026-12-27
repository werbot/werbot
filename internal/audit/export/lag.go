package export

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// lagScrapeTimeout bounds the query behind one scrape of the lag metric.
const lagScrapeTimeout = 5 * time.Second

// registerLagMetric adds werbot_audit_sink_lag_seconds: every scrape reads
// the lag of each enabled sink from the database, so every replica reports
// the current value and a disabled or deleted sink has no series. A failed
// read exports no series rather than a stale one.
func registerLagMetric(d Deps) {
	d.Metrics.GaugeVecFunc("werbot_audit_sink_lag_seconds", "Seconds the audit sink is behind: since its last run without an error, or the age of the first event that waits if that is more.",
		"sink", func() map[string]int64 {
			ctx, cancel := context.WithTimeout(context.Background(), lagScrapeTimeout)
			defer cancel()
			lags, err := sinkLags(ctx, d)
			if err != nil {
				d.Logger.WarnContext(ctx, "audit sink lag not read", "error", err)
				return nil
			}
			series := make(map[string]int64, len(lags))
			for id, lag := range lags {
				series[id.String()] = lag
			}
			return series
		})
}

// sinkLags is SinkLags of every enabled sink.
func sinkLags(ctx context.Context, d Deps) (lags map[uuid.UUID]int64, err error) {
	err = dbx.System(ctx, d.Pool, dbx.ReasonFanout, func(tx pgx.Tx) (err error) {
		lags, err = SinkLags(ctx, dbq.New(tx), nil)
		return err
	})
	return lags, err
}

// SinkLags is by how many seconds the sinks of org, nil: every enabled one, are behind,
// by sink id.
func SinkLags(ctx context.Context, q *dbq.Queries, org *uuid.UUID) (map[uuid.UUID]int64, error) {
	rows, err := q.SinkLags(ctx, org)
	lags := make(map[uuid.UUID]int64, len(rows))
	for _, r := range rows {
		lags[r.ID] = r.LagSeconds
	}
	return lags, err
}
