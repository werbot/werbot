package ratelimit

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

// ask adds i requests of the i-th of n new organizations and returns the ids.
func ask(top *Top, n int) (orgs []uuid.UUID) {
	for i := range n {
		orgs = append(orgs, uuid.New())
		for range i + 1 {
			top.Add(orgs[i])
		}
	}
	return orgs
}

func TestTop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		top := NewTop()
		orgs := ask(top, 12)
		assert.Empty(t, top.Snapshot(), "the window still runs")
		time.Sleep(topWindow)
		want := map[string]int64{}
		for i := 2; i < 12; i++ {
			want[orgs[i].String()] = int64(i + 1)
		}
		assert.Equal(t, want, top.Snapshot())
		top.Add(orgs[0])
		assert.Equal(t, want, top.Snapshot(), "until the next window ends")
		time.Sleep(topWindow)
		assert.Equal(t, map[string]int64{orgs[0].String(): 1}, top.Snapshot())
		top.Add(orgs[0])
		time.Sleep(3 * topWindow)
		assert.Empty(t, top.Snapshot(), "nobody asked in the last window")
	})
}
