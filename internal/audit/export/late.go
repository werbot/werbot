package export

import "time"

// LateMetric counts, per sink and replica, the events delivered with the
// delivery time because they were older than the kind's MaxEventAge.
const LateMetric = "werbot_audit_sink_late_total"

// markLate gives every record of recs older than maxAge at now + margin (the
// delivery still to come) the time now, keeping its own in OriginalTime, and
// returns how many it marked. maxAge 0 is no window. Body is never changed,
// so the chain stays as formatted.
func markLate(recs []Record, maxAge, margin time.Duration, now time.Time) (n int) {
	if maxAge <= 0 {
		return 0
	}
	for i := range recs {
		if now.Add(margin).Sub(recs[i].Time) > maxAge {
			recs[i].OriginalTime, recs[i].Time, recs[i].Late = recs[i].Time, now, true
			n++
		}
	}
	return n
}
