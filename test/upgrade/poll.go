package upgrade

import (
	"context"
	"fmt"
	"time"
)

// Poll calls cond every 500 ms until it returns nil or timeout passes; then it
// returns cond's last error. Exported for the upgrade stand of the EE.
func Poll(timeout time.Duration, cond func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		err := cond(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("after %s: %w", timeout, err)
		case <-tick.C:
		}
	}
}
