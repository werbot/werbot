package limits_test

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/sdk"
)

// TestOfRequest: no key is no limit, and a value that would shut the organization out, or stand
// for none, counts as the smallest one.
func TestOfRequest(t *testing.T) {
	for _, c := range []struct {
		limits    map[sdk.Limit]int64
		perMinute int64
		statement time.Duration
	}{
		{nil, 0, 0},
		{map[sdk.Limit]int64{sdk.LimitAPIRate: 600, sdk.LimitStatementTimeoutMS: 10_000}, 600, 10 * time.Second},
		{map[sdk.Limit]int64{sdk.LimitAPIRate: 0, sdk.LimitStatementTimeoutMS: 0}, 1, time.Second},
		{map[sdk.Limit]int64{sdk.LimitAPIRate: -5, sdk.LimitStatementTimeoutMS: 1}, 1, time.Second},
		{map[sdk.Limit]int64{sdk.LimitAPIRate: math.MaxInt64, sdk.LimitStatementTimeoutMS: math.MaxInt64}, math.MaxInt32, math.MaxInt32 * time.Millisecond},
	} {
		perMinute, statement := limits.OfRequest(sdk.Plan{Limits: c.limits})
		assert.Equal(t, c.perMinute, perMinute, c.limits)
		assert.Equal(t, c.statement, statement, c.limits)
	}
}
