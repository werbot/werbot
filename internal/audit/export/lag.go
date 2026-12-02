package export

import (
	"context"
	"time"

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
	d.Metrics.GaugeVecFunc("werbot_audit_sink_lag_seconds", "Seconds since the audit sink last completed a delivery run.",
		"sink", func() map[string]int64 {
			ctx, cancel := context.WithTimeout(context.Background(), lagScrapeTimeout)
			defer cancel()
			lags, err := sinkLags(ctx, d)
			if err != nil {
				d.Logger.WarnContext(ctx, "audit sink lag not read", "error", err)
				return nil
			}
			return lags
		})
}

// sinkLags is the lag in seconds of every enabled sink by sink id.
func sinkLags(ctx context.Context, d Deps) (map[string]int64, error) {
	lags := map[string]int64{}
	err := dbx.System(ctx, d.Pool, dbx.ReasonFanout, func(tx pgx.Tx) error {
		sinks, err := dbq.New(tx).ListEnabledSinks(ctx)
		for _, s := range sinks {
			lags[s.ID.String()] = s.LagSeconds
		}
		return err
	})
	return lags, err
}
