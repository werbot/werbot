package gateway

import "time"

// Budget accounting (eviction, sweeper and metrics are in
// sshwindoweviction.go). A connection's charge is the sum of its channels' occupancy
// — each measured since that channel was last empty, so a drained channel costs ~0
// however many small packets it has moved — plus the base cost of its slotless channels
// and, when it runs no session, the connection itself. There is NO grace: a channel is
// charged from the moment it opens, so a flood cannot bank a free window before the
// charge starts. The read path is free while the live estimate — the memory MEASURED held
// at the last recompute (pinned) plus k times the input since — stays under the throttle
// ceiling (limit × 125/100); past it a reader blocks until the next recompute measures the
// real remainder and resets the input term, so a drained flood is released at once and a
// genuine flood is evicted. The limit therefore holds at any input speed.
const (
	windowKNum = 16 // k = 1.6, as windowKNum/windowKDen
	windowKDen = 10 //
	// windowChannelWindowSize is the SSH channel receive-window size.
	windowChannelWindowSize = 2 << 20
	// windowBufferElemBytes is the measured per-packet heap of one received channel-data node
	// in the SSH receive buffer (the server reclaims it on read).
	windowBufferElemBytes = 48
	// windowCapPerChannel is the measured worst-case heap one unread channel's receive window can
	// occupy; TestWindowCapHeapWithinKOfWire pins heap/wire ≤ k against the real SSH library.
	windowCapPerChannel    = windowChannelWindowSize * windowBufferElemBytes // 96 MiB
	windowMaxPacketPayload = 32 << 10                                        // 32768, the SSH max channel-data payload per packet
	// windowMinFrame is the smallest SSH binary-packet + channel-data overhead over EVERY
	// MAC and AEAD the gateway offers. `verified` sets no MACs, so x/crypto's SetDefaults
	// applies the default MAC list, whose thriftiest is hmac-sha1-96 (a 12-byte MAC) over a
	// stream/CTR cipher — smaller than any AEAD's 16-byte tag. Overhead: packet length(4) +
	// padding length(1) + minimum padding(4) + MAC(12) + msg type(1) + recipient channel(4)
	// + data-string length(4). A strict lower bound, so subtracting it never undercounts.
	windowMinFrame = 4 + 1 + 4 + 12 + 1 + 4 + 4 // = 30
	// windowEndedChannel is the measured heap and stacks of a channel that waits for the client
	// to answer its close, at most: windowChannelBase and the two packet buffers of x/crypto for
	// the output and stderr. TestEndedChannelsHoldTheirOutput holds it against the library.
	windowEndedChannel = 96 << 10
	windowChannelBase  = 16 << 10 // measured fixed heap+stack of an open channel beyond its window (stacks, channel struct); charged only to a SLOTLESS channel
	windowConnBase     = 80 << 10 // measured server-process heap+stack of one idle sessionless connection; the sessionless base is this plus min(wireIn, windowConnWireCap)
	// windowConnXfer is a per-connection transport overhead the occupancy estimate does not
	// otherwise see: x/crypto holds one accepted-but-not-yet-handed channel-data packet plus a
	// copy for every active connection, so the real heap exceeds the occupancy estimate by a
	// fixed, measured amount PER CONNECTION, independent of speed.
	// Charged to EVERY tracked connection so Λ and the eviction basis stay conservative; small
	// against a 2 MiB window, so it barely moves the throttle.
	windowConnXfer   = 20 << 10
	windowDrainGrace = 10 * time.Second      // time a wedged channel Close may block before the connection is force-closed, unless its client takes output
	windowDrainMin   = 160 << 10             // what a client takes at least in each windowDrainGrace to keep it
	windowDrainMax   = 4 * time.Minute       // the end of that
	windowStallMax   = 5 * time.Second       // time a client may take nothing while its connection lost a channel and the budget is over the ceiling
	windowStallAll   = time.Second           // time to give a shed channel back while everybody waits, over the highest ceiling
	windowDrainIdle  = 50 * time.Millisecond // a drain that got nothing for that long has emptied the buffer
	windowTick       = time.Second           // sweeper period
	// windowStuckMin is what a channel holds at least to count as stuck. Below it there is no
	// jam to end: a session that is over behind a paused pager holds no input, only its base.
	windowStuckMin = 64 << 10
	windowLogEvery = 10 * time.Second // rate limit on the "budget full" eviction log
	windowLowNum   = 85               // eviction drops the budget to windowLowNum/windowLowDen of the limit
	windowLowDen   = 100
	// windowRecomputeDelta is how many NEW unread bytes (wire read minus payload drained,
	// across all connections) must pile up before the read path schedules a recompute. It
	// only sets the recompute cadence; it never throttles. Small enough that a real flood is
	// re-measured within one window of crossing the limit, big enough that honest drained
	// traffic (whose unread delta is only framing) recomputes rarely.
	windowRecomputeDelta = 1 << 20 // 1 MiB of new input schedules a (non-forced) recompute
	// windowRecomputeMinInterval caps how often a NON-FORCED recompute (the cadence trigger)
	// may run from the read path. A reader that has exhausted the headroom forces a recompute
	// that IGNORES this interval, so the limit holds at any speed. The 1 s sweeper is the
	// unconditional backstop.
	windowRecomputeMinInterval = 10 * time.Millisecond // at most 100 cadence recomputes a second
	// windowThrottleNum/Den is the read ceiling: reading is free while Λ (the measured remainder
	// plus k times the NET input — wire read minus payload relayed out — since the last
	// recompute) stays at or under windowThrottleNum/windowThrottleDen of the limit. It advises;
	// eviction, not this ceiling, holds the hard memory bound.
	windowThrottleNum = 125
	windowThrottleDen = 100
	// windowOtherNum is the ceiling for a connection whose owner is NOT hot: 1.5× the limit. The
	// 0.25× gap above the hot ceiling is the per-budget headroom reserved for honest owners.
	windowOtherNum = 150
	// windowConnWireCap bounds the per-connection wire term of the sessionless base: a
	// connection can buffer about this much in transport and bufio state beyond its channel
	// windows, so the base grows with min(wireIn, windowConnWireCap).
	windowConnWireCap = 256 << 10
	// windowMaxChannelsPerConn caps the open channels of one connection, so a single
	// connection cannot pin unbounded per-channel base by opening thousands of channels.
	windowMaxChannelsPerConn = 512
	// windowOwnChannels of them are for the channels the client opens itself. The connections
	// to all its remote forwards share the rest: they come from others, and must not keep the
	// client from a new command.
	windowOwnChannels = 64
	// windowMaxUnanswered is how many channels of a connection may wait longer than
	// windowAnswerGrace for the client to answer their close. A target that restarts closes
	// many at once, and the client answers those within a round trip, unless its link is busy:
	// then the close waits behind the output that is on its way.
	windowMaxUnanswered = 64
	windowAnswerGrace   = 30 * time.Second
	// windowGateMaxWait bounds how long a reader blocks on the throttle before a safety
	// release, so a wedged recompute can never deadlock a connection forever.
	windowGateMaxWait = 5 * time.Second
)
