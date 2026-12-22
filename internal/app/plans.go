package app

import (
	"log/slog"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/limits"
)

// orgPlanChanged handles werbot_org_plan_changed: it forgets the cached plan
// of the organization in the payload ("*": every plan) and tells changed (the
// hub) to rebuild its snapshots. It runs on the LISTEN goroutine, so it never
// asks the source itself. Any session can NOTIFY: other payloads are logged
// and dropped.
func orgPlanChanged(plans *limits.Plans, changed func(payload string), logger *slog.Logger) func(payload string) {
	return func(payload string) {
		if payload == "*" {
			plans.InvalidateAll()
			changed(payload)
			return
		}
		org, err := uuid.Parse(payload)
		if err != nil || org == uuid.Nil {
			logger.Warn("ignoring org_plan_changed payload", "payload", payload)
			return
		}
		plans.Invalidate(org)
		changed(org.String())
	}
}
