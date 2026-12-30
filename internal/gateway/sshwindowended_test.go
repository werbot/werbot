package gateway

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// What an ended channel holds is charged once and given back once, whichever comes first.
func TestEndedChannelCharge(t *testing.T) {
	type channel = *windowChannel
	shed := func(b *windowBudget) func(channel) {
		return func(ch channel) { b.mu.Lock(); b.removeLocked(ch); b.mu.Unlock(); evicts(ch) }
	}
	answered := func(ch channel) { ch.over(false) }
	for name, tc := range map[string]struct {
		steps func(b *windowBudget) []func(channel)
		want  int64
	}{
		"closed":                      {func(*windowBudget) []func(channel) { return []func(channel){closes} }, windowEndedChannel},
		"shed":                        {func(b *windowBudget) []func(channel) { return []func(channel){shed(b)} }, windowEndedChannel},
		"shed, then closed":           {func(b *windowBudget) []func(channel) { return []func(channel){shed(b), closes, closes} }, windowEndedChannel},
		"closed, then shed":           {func(b *windowBudget) []func(channel) { return []func(channel){closes, shed(b)} }, windowEndedChannel},
		"closed, answered":            {func(*windowBudget) []func(channel) { return []func(channel){closes, answered} }, 0},
		"shed, closed, answered":      {func(b *windowBudget) []func(channel) { return []func(channel){shed(b), closes, answered} }, 0},
		"shed, answered, closed":      {func(b *windowBudget) []func(channel) { return []func(channel){shed(b), answered, closes} }, 0},
		"ended by the client, closed": {func(*windowBudget) []func(channel) { return []func(channel){answered, closes} }, 0},
		"answered twice":              {func(*windowBudget) []func(channel) { return []func(channel){closes, answered, answered} }, 0},
		"the connection ends, then over": {func(b *windowBudget) []func(channel) {
			return []func(channel){closes, func(ch channel) { b.deregisterConn(ch.cw) }, answered}
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			b, cw := newTestBudget(1<<40), &connWindow{}
			b.registerConn(cw, uuid.Nil)
			base := b.total()
			ch := newWindowChannel(quietChannel{closedAtOnce{}}, cw, b, uuid.Nil)
			for _, step := range tc.steps(b) {
				step(ch)
			}
			assert.Equal(t, tc.want, cw.ended.Load())
			if !cw.closed.Load() {
				assert.Equal(t, base+tc.want, b.total(), "with the fixed cost of the channel in it")
			} else {
				assert.Zero(t, b.total())
			}
		})
	}
}

// endedConn is a connection of person with n ended channels, and with a session when live.
func endedConn(b *windowBudget, person uuid.UUID, n int, live bool) (cw *connWindow, cause func() error) {
	cw = &connWindow{conn: &fakeCloser{}, budget: b}
	b.registerConn(cw, person)
	for range n {
		closes(newWindowChannel(quietChannel{closedAtOnce{}}, cw, b, person))
	}
	var ended error
	if live {
		ch, cl := newWindowChannel(quietChannel{closedAtOnce{}}, cw, b, person), newSSHClient()
		ch.slotted.Store(true)
		cl.end = func(cause error) { ended = cause }
		ch.client.Store(cl)
	}
	return cw, func() error { return ended }
}

// Several people hold the budget with ended channels, no one of them over a quarter. A pass
// closes connections, first of the person with the most, a session in one or not, and sheds
// nothing live. The closed ones are out of the next pass at once.
func TestPassClosesConnectionsOfEndedChannels(t *testing.T) {
	const limit = 100 << 20
	for name, session := range map[string]bool{"no session": false, "a session in each": true} {
		t.Run(name, func(t *testing.T) {
			b := newTestBudget(limit)
			b.recomputing.Store(true) // no pass before all are there
			logged := &syncBuffer{}
			b.logger.Store(slog.New(slog.NewTextHandler(logged, nil)))
			var holders []*connWindow
			var causes []func() error
			for i := range 20 { // about 94 MiB, five people with less than a quarter each
				cw, cause := endedConn(b, uuid.NewSHA1(uuid.Nil, []byte{byte(i / 4)}), 60-i, session)
				holders, causes = append(holders, cw), append(causes, cause)
			}
			honest, honestCause := endedConn(b, uuid.New(), 10, true)
			busy, input := &connWindow{conn: &fakeCloser{}}, []*windowChannel(nil)
			for range 4 { // uploads that wait for their target
				ch := &windowChannel{cw: busy}
				ch.slotted.Store(true)
				b.register(busy, ch, uuid.New())
				input = append(input, ch)
			}
			busy.wireIn.Store(12 << 20)
			require.Greater(t, b.total(), int64(limit))

			channels, conns := b.recomputeAndEvict(time.Now())
			assert.Empty(t, channels, "nothing live is shed")
			require.NotEmpty(t, conns)
			assert.Equal(t, holders[:len(conns)], conns, "most first")
			assert.LessOrEqual(t, b.total(), int64(limit)*windowLowNum/windowLowDen)
			for i := range conns {
				if session {
					assert.Equal(t, causeOverflow, causes[i]())
				}
			}
			assert.NoError(t, causes[len(conns)]())
			assert.NoError(t, honestCause())
			assert.Contains(t, logged.String(), "has not answered the end of the most channels")

			channels, conns = b.recomputeAndEvict(time.Now())
			assert.Empty(t, channels)
			assert.Empty(t, conns, "what was closed counts no more")
			assert.Contains(t, b.conns, honest)
			assert.Len(t, b.conns[busy].channels, len(input))
		})
	}
}

// As long as ended channels hold no more than a quarter, or the budget is not over its limit,
// no connection closes for them.
func TestPassKeepsConnectionsOfEndedChannels(t *testing.T) {
	const limit = 100 << 20
	flood := func(b *windowBudget, mib int64) *windowChannel { // of one person, on a connection with a session
		cw := &connWindow{conn: &fakeCloser{}}
		ch := &windowChannel{cw: cw}
		ch.slotted.Store(true)
		b.register(cw, ch, uuid.New())
		cw.wireIn.Store(mib << 20)
		return ch
	}
	t.Run("not over the limit", func(t *testing.T) {
		b := newTestBudget(limit)
		b.recomputing.Store(true) // no pass before all are there
		for range 10 {
			endedConn(b, uuid.New(), 64, true) // 60 MiB
		}
		channels, conns := b.recomputeAndEvict(time.Now())
		assert.Empty(t, channels)
		assert.Empty(t, conns)
	})
	t.Run("not over a quarter", func(t *testing.T) {
		b := newTestBudget(limit)
		b.recomputing.Store(true) // no pass before all are there
		for range 4 {
			endedConn(b, uuid.New(), 64, true) // 24 MiB
		}
		ch := flood(b, 60)
		channels, conns := b.recomputeAndEvict(time.Now())
		assert.Equal(t, []*windowChannel{ch}, channels, "the input is what is too much")
		assert.Empty(t, conns)
	})
	t.Run("back at the quarter", func(t *testing.T) {
		b := newTestBudget(limit)
		b.recomputing.Store(true) // no pass before all are there
		for range 10 {
			endedConn(b, uuid.New(), 64, true)
		}
		ch := flood(b, 60)
		channels, conns := b.recomputeAndEvict(time.Now())
		assert.Equal(t, []*windowChannel{ch}, channels)
		assert.Len(t, conns, 6, "four hold 24 MiB")
	})
	t.Run("a few beside many small connections", func(t *testing.T) {
		b := newTestBudget(limit)
		b.recomputing.Store(true)                       // no pass before all are there
		honest, _ := endedConn(b, uuid.New(), 10, true) // the most on one connection
		for i := range 800 {
			endedConn(b, uuid.NewSHA1(uuid.Nil, []byte{byte(i % 4)}), 1+7*(i%2), true)
		}
		_, conns := b.recomputeAndEvict(time.Now())
		assert.NotEmpty(t, conns)
		assert.Contains(t, b.conns, honest)
	})
}

// A real client that leaves the ends of its channels unanswered, with a session beside them.
// The charge is what the library holds: with less output it is less, never more.
func TestEndedChannelsHoldTheirOutput(t *testing.T) {
	const channels = 200
	const written = 64 << 10                                      // to each of the two outputs
	b := newTestBudget(2 * channels * windowEndedChannel * 7 / 8) // over once both connections have their channels
	muted := make(chan struct{})
	withConnector(t, funcConn{typ: "flood", kinds: []Kind{KindExec}, serve: func(ctx context.Context, s *Session) error {
		if s.Exec.Command == "wait" {
			<-ctx.Done()
			return nil
		}
		if s.Exec.Command == "output" {
			_, _ = s.Exec.Stdout.Write(make([]byte, written))
			_, _ = s.Exec.Stderr.Write(make([]byte, written))
		}
		<-muted
		return nil
	}})
	cfg := Config{MaxSessions: 2*channels + 1}
	e := newSSHEnv(t, cfg)
	e.m["rflood"] = uuid.New()
	e.f.setPolicy(compileTest(t, e.m, sshPolicies, nil, res{"rflood", "flood", "flood"}))
	e.serveBudget(t, cfg, time.Minute, b)
	held := func(command string) (*gossh.Client, *connWindow, int64) {
		c, _ := e.deafClient(t)
		var cw *connWindow
		b.mu.Lock()
		for w := range b.conns {
			if w.ended.Load() == 0 {
				cw = w
			}
		}
		b.mu.Unlock()
		before := sshWindowHeap()
		for range channels {
			ch, reqs, err := c.OpenChannel("session", nil)
			require.NoError(t, err)
			go gossh.DiscardRequests(reqs)
			_, err = ch.SendRequest("exec", true, gossh.Marshal(struct{ Command string }{command}))
			require.NoError(t, err)
			if command == "output" {
				_, err = io.CopyN(io.Discard, ch, written)
				require.NoError(t, err)
				_, err = io.CopyN(io.Discard, ch.Stderr(), written)
				require.NoError(t, err)
			}
			mute(ch)
			muted <- struct{}{}
		}
		require.Eventually(t, func() bool { return cw.ended.Load() == channels*windowEndedChannel }, 10*time.Second, 5*time.Millisecond)
		return c, cw, (sshWindowHeap() - before) / channels
	}
	c, cw, quiet := held("quiet")
	_, _, output := held("output")
	t.Logf("%d KiB for a channel with its client, %d KiB more with output", quiet>>10, (output-quiet)>>10)
	assert.Greater(t, output-quiet, int64(windowEndedChannel-windowChannelBase)*3/4, "positive control: both output buffers are held")
	assert.LessOrEqual(t, output-quiet, int64(windowEndedChannel-windowChannelBase)*11/10, "with what else the process allocates: 76 to 86 KiB were measured")

	id := e.opened(t, func() { startCommand(t, c, false, "wait") })
	require.Eventually(t, func() bool { // open is not yet its slot, and only a session with one ends with the cause
		b.mu.Lock()
		defer b.mu.Unlock()
		track := b.conns[cw]
		return track != nil && hasSession(track)
	}, 10*time.Second, time.Millisecond)
	_, conns := func() ([]*windowChannel, []*connWindow) {
		v, w := b.recomputeAndEvict(time.Now())
		b.drainVictims(v, w)
		return v, w
	}()
	require.Equal(t, []*connWindow{cw}, conns, "the older of two with the same")
	_ = c.Wait()
	e.requireFreed(t, id, string(causeOverflow))
	require.Eventually(t, func() bool { return cw.ended.Load() == 0 }, 5*time.Second, time.Millisecond, "over comes for each channel after the connection")
}
