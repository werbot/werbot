package sqlclass

import (
	"math"
	"testing"
)

func TestDearCount(t *testing.T) {
	for _, c := range []struct {
		limit int64
		cpus  int
		want  int
	}{
		{math.MaxInt64, 8, 2}, {math.MaxInt64, 1, 1}, {math.MaxInt64, 3, 1},
		{920 << 20, 8, 1}, {2 << 30, 8, 2}, {4 << 30, 8, 4}, {64 << 30, 64, 4}, {64 << 30, 4, 2}, {100 << 20, 8, 1},
	} {
		if got := dearCount(c.limit, c.cpus); got != c.want {
			t.Errorf("limit %d MiB, %d CPUs: %d places, want %d", c.limit>>20, c.cpus, got, c.want)
		}
	}
}
