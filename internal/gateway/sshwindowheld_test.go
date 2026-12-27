package gateway

import (
	"context"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

const heldLimit = 48 << 20

// heldBudget is a budget whose passes are those of the test. What they shed drains only when
// the test drains it.
func heldBudget() *windowBudget {
	b := newTestBudget(heldLimit)
	b.recomputing.Store(true)
	return b
}

// requireNothingShed runs passes over b: none takes anything.
func requireNothingShed(t *testing.T, b *windowBudget) {
	t.Helper()
	for range 3 {
		channels, conns := b.recomputeAndEvict(time.Now())
		require.Empty(t, channels, "channels shed")
		require.Empty(t, conns, "connections closed")
	}
}

// A pass sheds nothing for what an earlier one shed and what is still draining: not a channel
// in use, and not a connection without a session. The throttle counts it until it is gone.
func TestWindowHeldDrainShedsNothingMore(t *testing.T) {
	alice := uuid.New()
	b := heldBudget()
	input := func() *windowChannel {
		cw := &connWindow{}
		ch := &windowChannel{cw: cw}
		b.register(cw, ch, alice)
		cw.wireIn.Store(40 << 20) // 64 MiB with k
		return ch
	}
	first := input()
	channels, conns := b.recomputeAndEvict(time.Now())
	require.Equal(t, []*windowChannel{first}, channels)
	require.Empty(t, conns)
	held := first.drainBytes
	require.Greater(t, held, b.hotCeil())

	idle, busy := &connWindow{}, &connWindow{}
	b.registerConn(idle, alice)
	running := &windowChannel{cw: busy}
	running.slotted.Store(true)
	b.register(busy, running, alice)
	busy.wireIn.Store(27 << 20)
	require.Greater(t, b.total(), int64(heldLimit*windowLowNum/windowLowDen))
	requireNothingShed(t, b)
	assert.Equal(t, b.total()+held, b.pinned.Load(), "it is not forgotten")
	assert.False(t, b.admit(), "new input waits for its place")

	busy.wireIn.Store(1 << 20)
	second := input()
	channels, conns = b.recomputeAndEvict(time.Now())
	assert.Equal(t, []*windowChannel{second}, channels, "what comes on top is shed all the same")
	assert.Empty(t, conns, "and that is enough")

	b.releaseDrain(first)
	b.releaseDrain(second)
	requireNothingShed(t, b)
	assert.True(t, b.admit())
}

// What came into a shed channel since the last pass counts when a pass looks for the person who
// holds the most: it takes from her and not from the others.
func TestWindowShedInputNamesItsOwner(t *testing.T) {
	alice := uuid.New()
	b := heldBudget() // a quarter is 12 MiB
	input := func(person uuid.UUID, wire int64) *windowChannel {
		cw := &connWindow{}
		ch := &windowChannel{cw: cw}
		b.register(cw, ch, person)
		cw.wireIn.Store(wire)
		return ch
	}
	shed := input(alice, 40<<20)
	channels, _ := b.recomputeAndEvict(time.Now())
	require.Equal(t, []*windowChannel{shed}, channels)
	shed.cw.wireIn.Store(1 << 20)
	requireNothingShed(t, b)

	shed.cw.wireIn.Store(20 << 20)
	hers := input(alice, 3<<20)
	for range 6 {
		input(uuid.New(), 6<<20) // 10 MiB with k
	}
	channels, conns := b.recomputeAndEvict(time.Now())
	assert.Equal(t, []*windowChannel{hers}, channels)
	assert.Empty(t, conns)
}

// The same on a real connection: its running session and the connection itself stay.
func TestWindowHeldDrainKeepsConnection(t *testing.T) {
	b := heldBudget()
	e := holdSSH(t, b)
	c, _ := e.deafClient(t)
	var held []*windowChannel
	for range 40 {
		e.endMuted(t, e.startMuted(t, c, "wait", windowChannelWindowSize), "max_duration")
		if held, _ = b.recomputeAndEvict(time.Now()); held != nil {
			break
		}
	}
	require.NotEmpty(t, held, "positive control: the budget is full")
	requireNothingShed(t, b)

	id := e.startMuted(t, c, "wait", windowMaxPacketPayload)
	requireNothingShed(t, b)
	assert.Contains(t, e.p.active.ids(), id)
	requireAlive(t, c)

	b.drainVictims(held, nil)
	require.Eventually(t, func() bool { return b.draining.Load() == 0 }, 5*time.Second, 5*time.Millisecond)
}

// Input does not fill the place of what is still draining, neither on other channels nor on
// the shed ones, whose clients still have the rest of a window: the heap stays under the
// highest ceiling of the throttle.
func TestWindowHeldDrainBoundsHeap(t *testing.T) {
	const clients = 80 // each with 2 MiB for a channel that nobody reads
	start := sshWindowHeap()
	for name, first := range map[string]int{
		"on other channels": windowChannelWindowSize, // over the limit only by what comes, which some lose
		"on shed channels":  windowStuckMin,          // which all lose
	} {
		t.Run(name, func(t *testing.T) {
			b := heldBudget()
			e := inputSSH(t, b, 2*clients)
			var inputs []io.Writer
			for range clients {
				c, _ := e.deafClient(t)
				startInput(t, c, "read") // the connection has a session in use
				inputs = append(inputs, startInput(t, c, "wait"))
			}
			before := sshWindowHeap()
			if first < windowChannelWindowSize {
				for _, in := range inputs {
					_, err := in.Write(make([]byte, first))
					require.NoError(t, err)
				}
				last := int64(0)
				require.Eventually(t, func() bool {
					n := b.wireSince.Load()
					all := n > int64(clients*first) && n == last
					last = n
					return all
				}, 5*time.Second, 50*time.Millisecond)
				resetBlocked(t, b)
				full := crowd(b, e.m["u1"])
				shed, _ := b.recomputeAndEvict(time.Now())
				require.Len(t, shed, clients+1)
				b.releaseDrain(full)
			}
			block := make([]byte, windowMaxPacketPayload)
			for _, in := range inputs {
				go func() {
					for left, err := windowChannelWindowSize-windowStuckMin, error(nil); left > 0 && err == nil; left -= len(block) {
						_, err = in.Write(block)
					}
				}()
			}
			var most int64
			for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(windowRecomputeMinInterval) {
				resetBlocked(t, b)
				b.recomputeAndEvict(time.Now())
				most = max(most, sshWindowHeap()-before)
			}
			t.Logf("heap %d MiB, draining %d MiB", most>>20, b.draining.Load()>>20)
			require.Greater(t, most, b.limit/2, "positive control: the input came")
			assert.Less(t, most, b.otherCeil())
		})
		require.Eventually(t, func() bool { return sshWindowHeap()-start < heldLimit/4 }, 10*time.Second, 50*time.Millisecond, "the next measurement starts without it")
	}
}

// resetBlocked is what the sweeper does before a pass, for two ticks, until
// every question has its answer.
func resetBlocked(t *testing.T, b *windowBudget) {
	t.Helper()
	b.mu.Lock()
	var asked []*windowChannel
	for range 2 {
		for _, tr := range b.conns {
			for ch := range tr.channels {
				ch.maybeResetBlocked()
				asked = append(asked, ch)
			}
		}
	}
	b.mu.Unlock()
	require.Eventually(t, func() bool {
		return !slices.ContainsFunc(asked, func(ch *windowChannel) bool { return ch.asking.Load() })
	}, 5*time.Second, time.Millisecond)
}

// inputSSH is a front on b with room for sessions. The command "read" reads its input, "wait"
// does nothing, "output" sends without an end after the first byte of its input.
func inputSSH(t *testing.T, b *windowBudget, sessions int) *sshEnv {
	t.Helper()
	cfg := Config{MaxSessions: sessions}
	withConnector(t, funcConn{typ: "flood", kinds: []Kind{KindExec, KindStream}, serve: func(ctx context.Context, s *Session) error {
		switch s.Exec.Command {
		case "read":
			go func() { _, _ = io.Copy(io.Discard, s.Exec.Stdin) }()
		case "output":
			go func() {
				_, _ = s.Exec.Stdin.Read(make([]byte, 1))
				floodWrites(ctx, s.Exec.Stderr)
			}()
		}
		<-ctx.Done()
		return nil
	}})
	e := newSSHEnv(t, cfg)
	e.m["rflood"] = uuid.New()
	e.f.setPolicy(compileTest(t, e.m, sshPolicies, nil, res{"rflood", "flood", "flood"}))
	// The grace is the real one: a session whose input was dropped gives its client that long.
	return e.serveBudget(t, cfg, 10*time.Second, b)
}

// startInput starts cmd on c, which takes its output, and returns its input.
func startInput(t *testing.T, c *gossh.Client, cmd string) io.Writer {
	t.Helper()
	s, err := c.NewSession()
	require.NoError(t, err)
	s.Stderr = io.Discard
	in, err := s.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, s.Start(cmd))
	return in
}

// What a channel holds is charged in full whatever its neighbours sent and had read: in small
// packets or in large ones, with input from before the last emptiness of the channel or not.
func TestWindowChargeCoversUnread(t *testing.T) {
	const own, upload = 1 << 20, 1 << 30
	wire := func(payload, packet int64) int64 { return payload + (payload+packet-1)/packet*windowMinFrame } // the least there can be
	for _, packet := range []int64{1, 1000, windowMaxPacketPayload - 1, windowMaxPacketPayload} {
		for _, before := range []int64{0, 2 * windowChannelWindowSize} { // on two neighbours, unread at the baseline
			cw := &connWindow{}
			cw.chans.Store(3)
			ch := newWindowChannel(nil, cw, nil, uuid.Nil)
			cw.wireIn.Store(wire(before, packet))
			ch.resetBaseline()
			unread := wire(own, packet)
			cw.wireIn.Add(unread + wire(upload, packet))
			for _, read := range []int64{before, upload / 2, upload / 2} {
				cw.payloadRead.Add(read)
				assert.GreaterOrEqual(t, ch.occupancy(), min(unread*windowKNum/windowKDen, windowCapPerChannel), "packets of %d, %d before, %d read", packet, before, cw.payloadRead.Load())
			}
		}
	}
}

// Beside an upload a channel whose emptiness nobody can prove, one after CloseWrite, is
// charged for little more than the windows of its neighbours.
func TestWindowNeighbourFramingIsFree(t *testing.T) {
	const upload, packets = 10 << 30, 10 << 30 / windowMaxPacketPayload
	cw := &connWindow{}
	cw.chans.Store(2)
	ch := newWindowChannel(nil, cw, nil, uuid.Nil)
	cw.wireIn.Store(upload + packets*windowMinFrame)
	cw.payloadRead.Store(upload)
	assert.LessOrEqual(t, ch.occupancy(), int64(windowChannelWindowSize+windowChannelWindowSize/windowMaxPacketPayload*windowMinFrame)*windowKNum/windowKDen)
}

// droppedInput is a channel whose client sends extended data.
type droppedInput struct {
	gossh.Channel
	left io.Reader
}

func (c droppedInput) Stderr() io.ReadWriter {
	return struct {
		io.Reader
		io.Writer
	}{c.left, nil}
}

// The shed channels of a connection hold its input once, however many they are, and all of it.
// Extended data the gateway dropped is not in them.
func TestWindowShedInputCountsOnce(t *testing.T) {
	for name, tc := range map[string]struct{ input, dropped int64 }{
		"input":                    {input: 1 << 20},
		"input after dropped data": {input: 1 << 20, dropped: 64 << 20},
		"more than one can hold":   {input: 100 * windowChannelWindowSize},
	} {
		t.Run(name, func(t *testing.T) {
			b := heldBudget()
			cw, person := &connWindow{}, uuid.New()
			cw.wireIn.Store(tc.dropped)
			first := newWindowChannel(droppedInput{left: io.LimitReader(zeros{}, tc.dropped)}, cw, b, person)
			require.Eventually(t, func() bool { return b.payloadReadSince.Load() == tc.dropped }, 5*time.Second, time.Millisecond)
			first.resetBaseline()
			b.shed[first] = struct{}{}
			for range 120 {
				b.shed[newWindowChannel(nil, cw, nil, person)] = struct{}{}
			}
			cw.wireIn.Add(tc.input)
			b.recomputeAndEvict(time.Now())
			assert.EqualValues(t, tc.input*windowKNum/windowKDen, b.draining.Load())
		})
	}
}

// What was read is gone with the framing its packets had at least: else the bound of a
// connection grows with every GiB that goes through it.
func TestWindowFramingOfReadIsGone(t *testing.T) {
	const packets = 1000
	cw := &connWindow{}
	cw.wireIn.Store(packets * (windowMaxPacketPayload + windowMinFrame))
	cw.payloadRead.Store(packets * windowMaxPacketPayload)
	assert.Zero(t, cw.unread())
}

// An idle terminal is proved empty once in a tick, a moment after it: it is not stuck between two
// proofs, and it is when one is missing.
func TestWindowStuckNeedsAMissingProof(t *testing.T) {
	now := time.Now()
	ch := &windowChannel{}
	ch.lastEmpty.Store(now.Add(-windowTick - 2*windowDrainIdle).UnixNano())
	assert.False(t, ch.isStuck(now))
	ch.lastEmpty.Store(now.Add(-2 * windowTick).UnixNano())
	assert.True(t, ch.isStuck(now))
}
