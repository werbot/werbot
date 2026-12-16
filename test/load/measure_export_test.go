//go:build load

package load_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/test/load"
)

// TestLoadHelpers uses the helpers as another module's load tests do (EE L7):
// go test -tags load -short -run LoadHelpers ./test/load/
func TestLoadHelpers(t *testing.T) {
	d := make([]time.Duration, 0, 100)
	for i := 100; i >= 1; i-- {
		d = append(d, time.Duration(i)*time.Millisecond)
	}
	assert.Equal(t, 99*time.Millisecond, load.P99(d), "nearest rank: ceil(0.99*100) = 99")
	assert.Equal(t, 50*time.Millisecond, load.P50(d), "nearest rank: ceil(0.5*100) = 50")
	assert.Equal(t, int64(840_000_000), load.GatewayBudget(2500)) // 10 §10.1
	assert.Equal(t, int64(300_000_000+64_000*202), load.ServerBudget(202))

	direct := func() time.Duration { return time.Millisecond }
	proxied := func() time.Duration { return 3 * time.Millisecond }
	added50, added99, attempt := load.Overhead(t, direct, proxied, 10, 0, 5*time.Millisecond)
	assert.Equal(t, 2*time.Millisecond, added50)
	assert.Equal(t, 2*time.Millisecond, added99)
	assert.Equal(t, 1, attempt, "within budget at the first attempt")
}
