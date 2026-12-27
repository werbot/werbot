package tunnel

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// connect opens a stream of a new gateway of the pool of org and builds for it, as Connect does.
func (r *buildRig) connect(t *testing.T, org, pool uuid.UUID) *stream {
	t.Helper()
	s := r.stream(t, org)
	r.with(func(f *fake) {
		s.gw.ID = pool
		f.instances[s.gw.InstanceID] = s.gw
	})
	go func() {
		if snap, gen, err := r.hub.h.newSnapshot(context.Background(), org, pool); err == nil {
			s.offer(snap, gen)
		}
	}()
	return s
}

// A gateway that connects while a build waits for its turn is served by that build too.
func TestWaitingBuildServesConnectedGateway(t *testing.T) {
	onBuildRig(t, func(t *testing.T, r *buildRig) {
		r.plan = steps(buildPlan{takes: 3 * time.Second})
		r.stream(t, r.a)
		r.change(r.a, "first") // built from 0.5 to 3.5
		r.until(time.Second)
		r.change(r.a, "second") // waits until 3.5
		r.until(2 * time.Second)
		late := r.connect(t, r.a, uuid.New()) // its own build: from 2 to 3
		r.until(3100 * ms)
		wantSent(t, late, "second")
		r.change(r.a, "third")
		r.until(5 * time.Second)
		wantSent(t, late, "third")
	})
}

// The build of a connecting gateway that waited for another one of its pool is newer than a
// refresh that began meanwhile: the older data of the refresh does not follow it.
func TestConnectedGatewayDoesNotGoBack(t *testing.T) {
	onBuildRig(t, func(t *testing.T, r *buildRig) {
		r.plan = steps(buildPlan{takes: 2 * time.Second}, buildPlan{takes: 4 * time.Second})
		pool := uuid.New()
		r.connect(t, r.a, pool) // builds from 0 to 2
		r.until(100 * ms)
		late := r.connect(t, r.a, pool) // from 2 to 3
		r.change(r.a, "bound")          // refresh from 0.6 to 4.6
		r.until(time.Second)
		r.change(r.a, "revoked")
		r.until(3100 * ms)
		wantSent(t, late, "revoked")
		r.until(4700 * ms)
		wantSent(t, late, "")
		r.until(6 * time.Second)
		wantSent(t, late, "revoked")
	})
}
