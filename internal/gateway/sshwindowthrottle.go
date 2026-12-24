package gateway

import "time"

// windowBudget throttle half: the read-path ceiling (admit), the blocking backpressure
// (throttle), the single-flighted recompute trigger and the relief broadcast. Accounting
// and eviction are in sshwindowbudget.go and sshwindoweviction.go.

// live is Λ, the live memory estimate: the measured remainder plus bytes still draining
// (pinned = T) plus k times the NET input — wire bytes read in minus payload relayed out —
// since the last recompute. An honest transfer (arrives ≈ relayed) barely moves Λ; a flood
// that is not drained climbs it. Λ never undercounts the real memory: T measures the remainder
// by wire with the same coefficient k, so a read that drained an old remainder drops Λ no faster
// than the real memory it frees. Counting only the input (the old scheme) made an honest scp eat
// its own headroom, which starved it — Λ subtracts the reads so a drained stream keeps flowing.
func (b *windowBudget) live() int64 {
	return b.pinned.Load() + (b.wireSince.Load()-b.payloadReadSince.Load())*windowKNum/windowKDen
}

// hotCeil is the Λ ceiling for a connection of a HOT owner (one holding more than a quarter of
// the budget at the last recompute): 1.25× the limit. otherCeil is the ceiling for everyone else:
// 1.5× the limit. The 0.25× gap between them is the headroom reserved for honest owners while a
// flooder is already stopped, and it is a fixed fraction of the budget, so the total stays bounded
// by 1.5× regardless of the connection count.
func (b *windowBudget) hotCeil() int64   { return b.limit * windowThrottleNum / windowThrottleDen }
func (b *windowBudget) otherCeil() int64 { return b.limit * windowOtherNum / windowThrottleDen }

// admit reports whether a read may proceed at the HOT ceiling (Λ ≤ 1.25× the limit). A recompute
// measures the truth (pinned) and resets the input/read terms.
func (b *windowBudget) admit() bool {
	return b.live() <= b.hotCeil()
}

// throttle blocks the calling transport read loop while admit is false. Each round it forces a
// recompute (ignoring the cadence interval — single-flighted) and waits for the NEXT finished
// recompute to wake it: EVERY completed recompute broadcasts relief, not only one that drops the
// sum below the limit, so a reader re-checks admit on every pass and a drained flood is released
// at once. There is no periodic poll — a poll (the old 50 ms wait) delayed honest readers and is
// gone. A safety valve releases the reader after windowGateMaxWait so a wedged recompute cannot
// deadlock it. The relief channel is captured BEFORE triggering so the wake is never missed.
func (b *windowBudget) throttle(ceil int64) {
	deadline := time.Now().Add(windowGateMaxWait)
	for b.live() > ceil {
		relief := b.reliefChan()
		b.triggerEvict()
		d := time.Until(deadline)
		if d <= 0 {
			return
		}
		select {
		case <-relief:
		case <-time.After(d):
			return
		}
	}
}

// triggerEvict runs one recompute+eviction on its own goroutine, single-flighted so a
// flood does not pile up goroutines. The recompute measures and evicts under the lock and
// wakes waiters; the slow close+drain runs AFTER the single flight is released, so a stuck
// Close never blocks the next recompute. Never run eviction on the transport read loop: it
// closes and drains channels, which reenters the SSH stack and deadlocks.
func (b *windowBudget) triggerEvict() {
	if b.recomputing.CompareAndSwap(false, true) {
		go func() {
			defer func() {
				b.recomputing.Store(false) // always clear, even on panic, so recomputes never wedge
				if r := recover(); r != nil {
					if lg := b.logger.Load(); lg != nil {
						lg.Error("ssh: window recompute panicked", "panic", r)
					}
				}
			}()
			chV, connV := b.recomputeAndEvict(time.Now())
			b.drainVictims(chV, connV) // non-blocking: each evictDrain spawns its own goroutine
		}()
	}
}

func (b *windowBudget) reliefChan() <-chan struct{} {
	b.reliefMu.Lock()
	defer b.reliefMu.Unlock()
	return b.relief
}

// broadcastRelief wakes every throttled reader: the budget just dropped under the limit.
func (b *windowBudget) broadcastRelief() {
	b.reliefMu.Lock()
	defer b.reliefMu.Unlock()
	close(b.relief)
	b.relief = make(chan struct{})
}
