package gateway

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// A client that reads nothing any more, its transport full, does not keep the connection open
// after a panic: the close of the channel would wait for it.
func TestPanicWithDeafClient(t *testing.T) {
	fill, fail := make(chan struct{}), make(chan struct{})
	tr := &trap{}
	withConnector(t, trapConn{trap: tr, funcConn: funcConn{typ: "flood", kinds: []Kind{KindStream}, serve: func(ctx context.Context, s *Session) error {
		if s.Target == silentTarget {
			<-fail
			return errors.New("failed")
		}
		<-fill
		floodWrites(ctx, s.Stream)
		return nil
	}}})
	e := newSSHEnv(t, Config{})
	e.m["rflood"] = uuid.New()
	e.f.setPolicy(compileTest(t, e.m, sshPolicies, nil, res{"rflood", "flood", "flood"}))
	e.serveBudget(t, Config{}, time.Minute, newTestBudget(1<<40))
	c, dc := e.deafClient(t)
	openKinds["silent stream"](t, c)
	for range 9 { // their windows hold more than the buffers of the transport
		openKinds["stream"](t, c)
	}
	dc.deaf.Store(true)
	close(fill)
	var last int64
	for n := e.sent(); n == 0 || n != last; n = e.sent() { // until the writes wait
		last = n
		time.Sleep(200 * time.Millisecond)
	}
	tr.set.Store(true)
	close(fail)
	require.Eventually(t, func() bool { return e.p.active.used() == 0 }, 10*time.Second, 10*time.Millisecond)
	require.Contains(t, scrape(t, e.reg), panicsTotal+"1\n")
}

// sent is how many bytes the open sessions wrote to their clients.
func (e *sshEnv) sent() (n int64) {
	for _, id := range e.p.active.ids() {
		n += e.p.active.countersOf(id).load()[1]
	}
	return n
}
