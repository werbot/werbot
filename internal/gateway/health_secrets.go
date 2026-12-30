package gateway

import (
	"context"
	"maps"
	"slices"
	"sync"

	sdksecrets "github.com/werbot/werbot/sdk/secrets"
)

// storeHealth checks once, probeParallel at a time, each secret store the
// references of the probed resources use, with Ping only: no value is read
// and nothing is audited. A resource with a store that fails is not ok with
// the store refusal text, whatever its target probe said.
func (h *prober) storeHealth(ctx context.Context, mine []probeTarget, results []healthResult) {
	if h.stores == nil {
		return
	}
	users := map[string][]int{} // store name -> indexes of mine
	for i, t := range mine {
		for _, name := range h.stores.StoresOf(t.id) {
			users[name] = append(users[name], i)
		}
	}
	names := slices.Collect(maps.Keys(users))
	failed := make([]bool, len(names))
	sem := make(chan struct{}, probeParallel)
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			cctx, cancel := context.WithTimeout(ctx, probeTimeout)
			defer cancel()
			failed[i] = h.stores.Ping(cctx, name) != nil
		})
	}
	wg.Wait()
	for i, name := range names {
		if failed[i] {
			for _, r := range users[name] {
				if results[r].err != localTargetHealth {
					results[r] = healthResult{err: sdksecrets.ErrUnavailable.Error()}
				}
			}
		}
	}
}
