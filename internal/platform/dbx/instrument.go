package dbx

import (
	"sync/atomic"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// reasons are the Reason constants, for the counters of Instrument.
var reasons = []Reason{
	ReasonLogin, ReasonSetup, ReasonBootstrap, ReasonTunnel, ReasonPartitions, ReasonRetention,
	ReasonFanout, ReasonInstance, ReasonDomains, ReasonSupport, ReasonPurge, ReasonUsage,
	ReasonModule, ReasonSession, ReasonEnroll, ReasonMaintenance, ReasonRate, ReasonCluster,
}

// systemTxTotal holds the counter of each reason; nil until Instrument.
var systemTxTotal atomic.Pointer[map[Reason]*metrics.Counter]

// Instrument counts System and SystemAsync transactions by reason in reg
// (werbot_db_system_tx_total{reason}); app calls it once where it builds the
// registry. Before the call nothing is counted.
func Instrument(reg *metrics.Registry) {
	m := make(map[Reason]*metrics.Counter, len(reasons))
	for _, r := range reasons {
		m[r] = reg.Counter("werbot_db_system_tx_total", "Database transactions run as werbot_system, by reason.", "reason", string(r))
	}
	systemTxTotal.Store(&m)
}

func countSystemTx(r Reason) {
	if m := systemTxTotal.Load(); m != nil {
		if c := (*m)[r]; c != nil {
			c.Inc()
		}
	}
}
