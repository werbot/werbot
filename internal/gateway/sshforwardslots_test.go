package gateway

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

const forwardedMax = windowMaxChannelsPerConn - windowOwnChannels

// slotsSSH is an SSH front over "flood" whose remote forwards are those of fwdTarget, with a
// client whose connections to them accept takes.
func slotsSSH(t *testing.T, accept func(gossh.NewChannel)) (*sshEnv, *gossh.Client, *connWindow) {
	t.Helper()
	b := newTestBudget(1 << 40)
	withConnector(t, funcConn{typ: "flood", kinds: []Kind{KindExec, KindStream}, serve: func(ctx context.Context, s *Session) error {
		if s.RemoteForward != nil {
			return fwdTarget(ctx, s)
		}
		return flood(ctx, s)
	}})
	e := newSSHEnv(t, Config{})
	e.m["rflood"] = uuid.New()
	e.f.setPolicy(compileTest(t, e.m, sshPolicies, nil, res{"rflood", "flood", "flood"}))
	e.serveBudget(t, Config{}, stuckGraceTest, b)
	c, _ := e.deafClient(t)
	opens := c.HandleChannelOpen("forwarded-tcpip")
	go func() {
		for nc := range opens {
			accept(nc)
		}
	}()
	return e, c, theConn(t, b)
}

// openRetry opens a connection to rf; x/crypto may not know the forward yet.
func openRetry(t *testing.T, rf *RemoteForward) io.ReadWriteCloser {
	t.Helper()
	var st io.ReadWriteCloser
	require.Eventually(t, func() bool {
		var err error
		st, err = rf.Open("127.0.0.1", 40000)
		return err == nil
	}, 5*time.Second, time.Millisecond)
	return st
}

// Connections to the remote forwards count among the channels of their SSH connection, all
// forwards together, and leave places for the channels the client opens itself.
func TestForwardedChannelsLeavePlaces(t *testing.T) {
	var mu sync.Mutex
	var client []gossh.Channel
	e, c, cw := slotsSSH(t, func(nc gossh.NewChannel) {
		ch, reqs, err := nc.Accept()
		if err != nil {
			return
		}
		go gossh.DiscardRequests(reqs)
		mu.Lock()
		defer mu.Unlock()
		client = append(client, ch)
	})
	var forwards []*RemoteForward
	for port := uint32(8700); port < 8702; port++ {
		require.True(t, sendForward(t, c, tcpipForward, "localhost", port))
		forwards = append(forwards, loadForward(t, port))
	}
	var open []io.ReadWriteCloser
	for i := range forwardedMax {
		open = append(open, openRetry(t, forwards[i%2]))
	}
	require.EqualValues(t, forwardedMax, cw.chans.Load())
	for range 3 {
		for _, rf := range forwards {
			_, err := rf.Open("127.0.0.1", 40000)
			require.ErrorIs(t, err, errForwardsFull)
		}
	}
	assert.Equal(t, 1, strings.Count(e.log.String(), "connection to a remote forward refused"), "the log is limited")

	for range windowOwnChannels - 1 {
		_, reqs, err := c.OpenChannel("session", nil)
		require.NoError(t, err)
		go gossh.DiscardRequests(reqs)
	}
	_, code := run(t, c, false, "done")
	require.Zero(t, code, "a new command")

	_, err := io.WriteString(open[0], "ping")
	require.NoError(t, err)
	buf := make([]byte, 4)
	mu.Lock()
	first := client[0]
	mu.Unlock()
	_, err = io.ReadFull(first, buf)
	require.NoError(t, err)
	require.Equal(t, "ping", string(buf), "the open ones go on")

	require.NoError(t, open[0].Close())
	again := openRetry(t, forwards[1])
	require.NoError(t, again.Close())
	for _, st := range open[1:] {
		_ = st.Close()
	}
	require.Eventually(t, func() bool { return cw.forwarded.Load() == 0 }, 5*time.Second, time.Millisecond, "every place comes back")
}

// A connection to a remote forward keeps its place until the client is done with it.
func TestForwardedChannelCountsUntilAnswered(t *testing.T) {
	accepted := make(chan gossh.Channel, 1)
	_, c, cw := slotsSSH(t, func(nc gossh.NewChannel) {
		if ch, reqs, err := nc.Accept(); err == nil {
			go gossh.DiscardRequests(reqs)
			accepted <- ch
		}
	})
	require.True(t, sendForward(t, c, tcpipForward, "localhost", 8710))
	st := openRetry(t, loadForward(t, 8710))
	mute(<-accepted)
	_ = st.Close()
	require.Never(t, func() bool { return cw.forwarded.Load() != 1 || cw.chans.Load() != 1 }, 200*time.Millisecond, 5*time.Millisecond)
	require.NoError(t, c.Close())
	require.Eventually(t, func() bool { return cw.forwarded.Load() == 0 && cw.chans.Load() == 0 }, 5*time.Second, time.Millisecond)
}

// A connection to a remote forward that the client refuses gives its place back.
func TestRefusedForwardedChannelLeaves(t *testing.T) {
	refused := make(chan struct{}, 1)
	_, c, cw := slotsSSH(t, func(nc gossh.NewChannel) {
		_ = nc.Reject(gossh.ConnectionFailed, "nobody listens")
		refused <- struct{}{}
	})
	require.True(t, sendForward(t, c, tcpipForward, "localhost", 8720))
	_, err := loadForward(t, 8720).Open("127.0.0.1", 40000)
	require.Error(t, err)
	<-refused
	assert.Zero(t, cw.forwarded.Load())
	assert.Zero(t, cw.chans.Load())
}

// The client's own channels may take every place.
func TestForwardedChannelsWithoutPlace(t *testing.T) {
	cw := &connWindow{}
	cw.chans.Store(windowMaxChannelsPerConn)
	require.False(t, cw.takeForwarded())
	assert.EqualValues(t, windowMaxChannelsPerConn, cw.chans.Load())
	assert.Zero(t, cw.forwarded.Load())
}
