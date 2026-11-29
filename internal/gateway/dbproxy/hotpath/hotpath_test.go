package hotpath_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

func TestPct(t *testing.T) {
	ds := []time.Duration{5, 1, 4, 2, 3, 10, 9, 8, 7, 6}
	assert.Equal(t, time.Duration(1), hotpath.Pct(ds, 0))
	assert.Equal(t, time.Duration(6), hotpath.Pct(ds, 50))
	assert.Equal(t, time.Duration(10), hotpath.Pct(ds, 99))
	assert.Equal(t, time.Duration(5), ds[0], "the input keeps its order")
}

func TestBestOf(t *testing.T) {
	calls := 0
	hotpath.BestOf(t, func() (bool, string) { calls++; return calls == 2, "r" })
	assert.Equal(t, 2, calls, "stops at the first attempt that passes")

	spy := &recorder{TB: t}
	calls = 0
	hotpath.BestOf(spy, func() (bool, string) { calls++; return false, "slow" })
	assert.Equal(t, hotpath.Attempts, calls)
	assert.True(t, spy.failed, "every attempt over budget fails the test")
}

// recorder is t with Errorf recorded instead of failing.
type recorder struct {
	testing.TB
	failed bool
}

func (r *recorder) Errorf(string, ...any) { r.failed = true }

func TestStand(t *testing.T) {
	t.Setenv("WERBOT_HOTPATH_STAND", "127.0.0.1:1")
	assert.Equal(t, "127.0.0.1:1", hotpath.Stand(t, "WERBOT_HOTPATH_STAND"))
}
