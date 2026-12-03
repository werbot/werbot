package config

import (
	"errors"
	"time"
)

// minAuditRetention is the shortest WERBOT_AUDIT_RETENTION: retention drops
// whole month partitions, so less than 30 days is refused.
const minAuditRetention = 720 * time.Hour

// auditRetention parses WERBOT_AUDIT_RETENTION: empty keeps audit and query
// events forever (0); otherwise a Go duration of at least 720h.
func auditRetention(v string) (time.Duration, error) {
	if v == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < minAuditRetention {
		return 0, errors.New("WERBOT_AUDIT_RETENTION: must be empty or at least 720h")
	}
	return d, nil
}
