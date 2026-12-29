package limits

import (
	"math"
	"time"

	"github.com/werbot/werbot/sdk"
)

// OfRequest returns what plan sets for each request of the organization: how many of them it
// may send a minute, and how long a statement of one may take. 0 means that the plan sets none.
func OfRequest(plan sdk.Plan) (perMinute int64, statement time.Duration) {
	return ofRequest(plan, sdk.LimitAPIRate), time.Duration(ofRequest(plan, sdk.LimitStatementTimeoutMS)) * time.Millisecond
}

// ofRequest is the limit l of plan, at least leastOf(l) and no more than PostgreSQL takes as a
// timeout; 0 without one.
func ofRequest(plan sdk.Plan, l sdk.Limit) int64 {
	v, ok := plan.Limits[l]
	if !ok {
		return 0
	}
	return min(max(v, leastOf(l)), math.MaxInt32)
}

// leastOf is the smallest value of l that counts: for the two limits of a request 0 would stand
// for none, and a statement that has some milliseconds would close the organization.
func leastOf(l sdk.Limit) int64 {
	if l == sdk.LimitStatementTimeoutMS {
		return 1000
	}
	return 1
}
