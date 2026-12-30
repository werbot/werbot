package sftpproxy

import (
	"context"
	"io"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

// heldTarget is a fakeFS that keeps its answers to READs until answer.
type heldTarget struct {
	*fakeTarget
	net.Conn // the gateway's end
	held     []packet
}

func startHeld(t *testing.T) *heldTarget {
	h := &heldTarget{}
	h.Conn, h.fakeTarget = startFake(t, 3, func(p packet, r request) []packet {
		if p.typ != typeRead {
			return fakeFS(p, r)
		}
		h.held = append(h.held, statusPacket(p.id, fxEOF, "End of file"))
		return nil
	})
	return h
}

// answer sends n of the answers kept.
func (h *heldTarget) answer(n int) {
	due := h.held[:n]
	h.held = slices.Clone(h.held[n:]) // before the answers: they let new READs in
	for _, p := range due {
		h.out <- p
	}
}

// sendReads writes n READs in the background, as a client that does not wait for
// answers; taken counts those the gateway has read.
func sendReads(cli io.Writer, n int) (taken *atomic.Int32) {
	taken = &atomic.Int32{}
	go func() {
		for i := range n {
			if _, err := cli.Write(readFrame(i)); err != nil {
				return
			}
			taken.Add(1)
		}
	}()
	return taken
}

// TestProxyPausesAtLimit: with 65 requests open, as many as an OpenSSH upload
// keeps, the gateway takes no more from the client; each answer lets one in, and
// none is lost.
func TestProxyPausesAtLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := startHeld(t)
		s := run(t, &fakeGuard{}, target.Conn, "/home/u")
		s.open(t)
		taken := sendReads(s.cli, 200)
		synctest.Wait()
		require.Empty(t, s.done, "Proxy ended at the limit")
		require.Equal(t, 65, countReqs(target.fakeTarget, "5"))
		for i := range 200 {
			require.Equal(t, min(65+i, 200), int(taken.Load()), "the gateway reads on at the limit")
			target.answer(1)
			synctest.Wait() // the next one goes before the client reads the answer
			require.Equal(t, min(66+i, 200), countReqs(target.fakeTarget, "5"))
			p, _, err := readPacket(s.cli, nil)
			require.NoError(t, err)
			require.Equal(t, uint32(i), p.id)
		}
		require.NoError(t, s.end(t))
	})
}

// TestProxyPauseUnreadAnswers: a client that sends without reading holds the
// gateway to 65 requests and the answer being written; once it reads, it gets all.
func TestProxyPauseUnreadAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target, f := startFake(t, 3, fakeFS)
		s := run(t, &fakeGuard{}, target, "/home/u")
		s.open(t)
		sendReads(s.cli, 1000)
		synctest.Wait()
		require.Empty(t, s.done, "Proxy ended at the limit")
		require.Equal(t, 66, countReqs(f, "5"))
		for range 1000 {
			_, _, err := readPacket(s.cli, nil)
			require.NoError(t, err)
		}
		require.NoError(t, s.end(t))
	})
}

// TestProxyPauseBeforeDecision: a request below the limit still gets the
// gateway's own ones to the target; one that waits is decided after the wait, by
// the rules of then.
func TestProxyPauseBeforeDecision(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target, g := startHeld(t), &fakeGuard{version: "v1"}
		s := run(t, g, target.Conn, "/home/u")
		s.open(t)
		stat := func(id int) []byte { return frame(cat([]byte{typeStat}, u32(uint32(id)), str("x"))) } //nolint:gosec // a test id
		for i := range MaxInFlight - 1 {
			_, err := s.cli.Write(readFrame(i))
			require.NoError(t, err)
		}
		_, err := s.cli.Write(stat(100))
		require.NoError(t, err)
		p, _, err := readPacket(s.cli, nil)
		require.NoError(t, err)
		require.Equal(t, packet{typ: typeAttrs, id: 100, body: u32(0)}, p)

		_, err = s.cli.Write(readFrame(MaxInFlight - 1))
		require.NoError(t, err)
		go func() { _, _ = s.cli.Write(stat(101)) }()
		synctest.Wait()
		require.Len(t, g.checked(), 1, "a request that waits was decided")
		g.publish("v2", denyIf(func(Op) bool { return true }, "closed"))
		target.answer(1)
		_, _, err = readPacket(s.cli, nil)
		require.NoError(t, err)
		p, _, err = readPacket(s.cli, nil)
		require.NoError(t, err)
		require.Equal(t, statusPacket(101, fxPermissionDenied, "closed"), p)
	})
}

// TestProxyPauseEnds: what ends a session ends the wait at the limit at once.
// The context is that of the access, the session, the gateway and the client's
// channel (gateway_test.TestPausedSFTPEnds).
func TestProxyPauseEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		end  func(s *session, target *heldTarget)
		want error
	}{
		"context over": {func(s *session, _ *heldTarget) { s.cancel() }, context.Canceled},
		"client gone":  {func(s *session, target *heldTarget) { _ = s.cli.Close(); target.answer(1) }, io.ErrClosedPipe},
		"target gone":  {func(_ *session, target *heldTarget) { _ = target.side.Close() }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				target := startHeld(t)
				s := run(t, &fakeGuard{}, target.Conn, "/home/u")
				s.open(t)
				sendReads(s.cli, 200)
				synctest.Wait()
				require.Empty(t, s.done, "Proxy ended at the limit")
				tc.end(s, target)
				synctest.Wait()
				require.Len(t, s.done, 1, "Proxy still waits")
				require.ErrorIs(t, s.wait(t), tc.want)
			})
		})
	}
}
