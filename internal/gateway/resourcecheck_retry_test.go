package gateway

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// A check that is not ok is repeated in the next pass, so that a repaired role shows
// there; one that is ok, with warnings too, waits for ResourceCheckInterval.
func TestResourceCheckRetriesFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := useRC(t, always(ResourceCheck{Error: "no rights"}))
		e := newRCEnv(rcres(1, 1))
		for n := 1; n <= 3; n++ {
			require.Equal(t, reported{err: "no rights"}, e.beat(t))
			require.Len(t, f.calls(), n, "each pass checks again")
			time.Sleep(healthEvery)
		}
		f.set(always(goodCheck))
		require.Equal(t, goodBeat, e.beat(t), "the repair shows in the next pass")
		start := time.Now()
		for time.Since(start) < ResourceCheckInterval-healthEvery {
			time.Sleep(healthEvery)
			require.Equal(t, goodBeat, e.beat(t))
		}
		require.Len(t, f.calls(), 4, "ok with warnings: not before the interval")
		time.Sleep(healthEvery)
		e.beat(t)
		require.Len(t, f.calls(), 5)
	})
}

// Targets that hang until the timeout in every pass take turns with the others: the
// checks wait in one queue, in which each resource has one place. So the check of a
// healthy one is late by at most a pass and one turn of all that hang.
func TestResourceCheckHangingTargetsShareSlots(t *testing.T) {
	const hanging = 9
	synctest.Test(t, func(t *testing.T) {
		healthy := uid(hanging)
		var mu sync.Mutex
		var at []time.Time
		f := useRC(t, func(ctx context.Context, r Resource) ResourceCheck {
			if r.ID == healthy {
				mu.Lock()
				defer mu.Unlock()
				at = append(at, time.Now())
				return goodCheck
			}
			<-ctx.Done()
			return ResourceCheck{Error: "no answer"}
		})
		var rs []Resource
		for i := range hanging + 1 {
			rs = append(rs, rcres(i, 1))
		}
		e := newRCEnv(rs...)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		start := time.Now()
		go func() { defer close(done); e.h.run(ctx, uid(0), func() []uuid.UUID { return nil }) }()
		time.Sleep(3 * time.Hour)
		end := time.Now()
		cancel()
		<-done
		synctest.Wait()

		turn := (hanging + resourceCheckParallel - 1) / resourceCheckParallel * ResourceCheckTimeout
		pass := time.Duration(float64(healthEvery) * (1 + healthJitter))
		require.Equal(t, resourceCheckParallel, f.maxRunning())
		require.Greater(t, len(f.calls())-len(at), 500, "the slots are taken all the time")
		require.NotEmpty(t, at)
		require.LessOrEqual(t, at[0].Sub(start), turn, "the first check")
		for i, last := range at {
			next := end
			if i+1 < len(at) {
				next = at[i+1]
			}
			require.LessOrEqual(t, next.Sub(last), ResourceCheckInterval+pass+turn)
		}
	})
}

// A target that does not answer its probe takes no slot and no credential; its last
// result stays. The check starts in the pass in which the probe succeeds.
func TestResourceCheckAfterProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := useRC(t, always(goodCheck))
		e := newRCEnv(rcres(1, 1))
		e.dials.setFail("10.0.2.1:6443", errors.New("connection refused"))
		require.Equal(t, reported{err: "connection refused"}, e.beat(t))
		require.Empty(t, f.calls())
		require.Empty(t, e.creds.asked())
		e.dials.setFail("10.0.2.1:6443", nil)
		require.Equal(t, goodBeat, e.beat(t), "the first check, in the pass of the first good probe")
		require.Len(t, f.calls(), 1)

		e.dials.setFail("10.0.2.1:6443", errors.New("connection refused"))
		e.creds.set(func(c *probeCreds) { c.version = 6 })
		require.Equal(t, reported{err: "connection refused", warnings: goodBeat.warnings, version: goodBeat.version}, e.beat(t))
		require.Len(t, f.calls(), 1, "not even for a new version")
		e.dials.setFail("10.0.2.1:6443", nil)
		require.Equal(t, goodBeat, e.beat(t))
		require.Len(t, f.calls(), 2)
	})
}

// A reference that does not resolve makes the resource not ok, for no session can
// start, and does not reach the connector. A server that refuses the credential, as
// an older one does, says nothing about the resource: the last result stays.
func TestResourceCheckReferenceNotResolved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := useRC(t, always(goodCheck))
		e := newRCEnv(rcres(1, 1))
		plain := e.h.checks.resolve
		broken := func(context.Context, []Secret) ([]Secret, int, error) {
			return nil, 0, errors.New("store: no such path")
		}
		unavailable := reported{err: "primary credential unavailable"}

		e.h.checks.resolve = broken
		require.Equal(t, unavailable, e.beat(t), "never resolved")
		require.Empty(t, f.calls())
		e.h.checks.resolve = plain
		require.Equal(t, goodBeat, e.beat(t), "asked again in the next pass")

		e.h.checks.resolve = broken
		require.Equal(t, goodBeat, e.beat(t), "resolved only when a check is due")
		time.Sleep(ResourceCheckInterval)
		require.Equal(t, unavailable, e.beat(t), "gone after a good check")
		require.Len(t, f.calls(), 1)

		e.h.checks.resolve = plain
		require.Equal(t, goodBeat, e.beat(t))
		e.creds.set(func(c *probeCreds) { c.primaryErr = connect.NewError(connect.CodeInvalidArgument, errors.New("slot")) })
		time.Sleep(ResourceCheckInterval)
		require.Equal(t, goodBeat, e.beat(t), "the server refused, the reference did not fail")
	})
}
