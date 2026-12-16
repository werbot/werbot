package gateway

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// Without a filter the list is nil and costs no allocation; filters come
// back in the order added.
func TestRuntimeFiltersNoAlloc(t *testing.T) {
	var none *Runtime
	rt := NewRuntime(metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	for _, r := range []*Runtime{none, rt} {
		assert.Nil(t, r.filters())
		assert.Zero(t, testing.AllocsPerRun(100, func() { _ = r.filters() }))
	}
	none.AddOutputFilter(OutputFilter{Feature: "x"}) // a nil Runtime ignores it

	rt.AddOutputFilter(OutputFilter{Feature: "a"})
	first := rt.filters()
	rt.AddOutputFilter(OutputFilter{Feature: "b"})
	require.Len(t, rt.filters(), 2)
	assert.Equal(t, []string{"a", "b"}, []string{rt.filters()[0].Feature, rt.filters()[1].Feature})
	assert.Len(t, first, 1, "a snapshot: a later AddOutputFilter does not change it")
}
