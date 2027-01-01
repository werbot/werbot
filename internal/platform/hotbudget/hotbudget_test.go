package hotbudget

import (
	"testing"
	"time"
)

func TestLimit(t *testing.T) {
	b := Budget{own: time.Second, github: time.Minute}
	for runner, want := range map[string]time.Duration{"": time.Second, "github": time.Minute, "GitHub": 0, "true": 0} {
		if got, err := b.limit(runner); got != want || (err != nil) != (want == 0) {
			t.Errorf("HOT_RUNNER=%q: %v, %v; want %v", runner, got, err, want)
		}
	}
}
