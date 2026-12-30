package tunnel

import (
	"context"
	"crypto/rand"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/httpserver"
)

// heldRelay hands every Bridge to the test and, like the relay, lets the
// handler return only when the test is done with the pipe: a realtimeFake
// returns as soon as the stream is reset, while a Write may still run.
type heldRelay chan bridgeCall

func (h heldRelay) Bridge(_ context.Context, gw Gateway, ticketID uuid.UUID, p Pipe) error {
	c := bridgeCall{gw: gw, ticket: ticketID, p: p, done: make(chan error, 1)}
	h <- c
	return <-c.done
}

// blockedWrite writes to p, which nobody reads, until it blocks; the channel
// gets the error that ends the writes.
func blockedWrite(p Pipe) <-chan error {
	chunk := make([]byte, streamFrameBytes)
	_, _ = rand.Read(chunk) // zeros would be compressed to nothing
	var wrote atomic.Int64
	failed := make(chan error, 1)
	go func() {
		for {
			if err := p.Write(chunk); err != nil {
				failed <- err
				return
			}
			wrote.Add(1)
		}
	}()
	for last := int64(-1); last != wrote.Load(); time.Sleep(500 * time.Millisecond) {
		last = wrote.Load()
	}
	return failed
}

// A gateway that takes no data of a stream does not hold up its close: the
// blocked Write ends within httpserver.CloseLimit, and so does that stream at the
// gateway. Another stream of the same connection goes on.
func TestStreamCloseEndsBlockedWrite(t *testing.T) {
	relay := make(heldRelay, 2)
	b := newBenchTLS(t, nil, nil, func(d *Deps) { d.Relay = relay })
	g := b.instance(t, b.org, uuid.New())
	good := dialStream(t, g, openFrame(uuid.NewString()))
	goodCall := <-relay
	streamUp(t, good, goodCall.p)

	st := g.client.Stream(context.Background())
	if err := st.Send(&gatewayv1.StreamRequest{Frame: openFrame(uuid.NewString())}); err != nil {
		t.Fatal(err)
	}
	c := <-relay
	failed := blockedWrite(c.p)

	closed := make(chan struct{})
	go func() { _ = c.p.Close("closed"); close(closed) }()
	select {
	case <-closed:
	case <-time.After(httpserver.CloseLimit + time.Second):
		t.Fatal("Close waits for the blocked Write")
	}
	select {
	case <-failed:
	case <-time.After(time.Second):
		t.Fatal("the blocked Write did not end")
	}
	c.done <- nil

	streamUp(t, good, goodCall.p)
	streamDown(t, good, goodCall.p)
	streamClose(t, good, goodCall)
	for { // what was sent before, then the reset
		if _, err := st.Receive(); err != nil {
			break
		}
	}
	for range 10 { // the relay closes a pipe again after the handler returned, which gave up its response writer
		if err := c.p.Close("closed"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// An open stream has no limit: a gateway that takes no data for longer than
// httpserver.CloseLimit still gets all of it once it reads.
func TestStreamOpenHasNoLimit(t *testing.T) {
	relay := make(heldRelay, 2)
	b := newBenchTLS(t, nil, nil, func(d *Deps) { d.Relay = relay })
	g := b.instance(t, b.org, uuid.New())
	st := dialStream(t, g, openFrame(uuid.NewString()))
	c := <-relay
	const size = 5 << 20 // more than the gateway's window of 4 MiB
	data := make([]byte, size)
	_, _ = rand.Read(data) // zeros would be compressed to nothing
	wrote := make(chan error, 1)
	go func() { wrote <- c.p.Write(data) }()
	time.Sleep(httpserver.CloseLimit * 5 / 4) // the Write stays blocked for longer than a close may
	select {
	case err := <-wrote:
		t.Fatalf("the Write ended early: %v", err)
	default:
	}
	got := 0
	for got < size {
		m, err := st.Receive()
		if err != nil {
			t.Fatalf("after %d bytes: %v", got, err)
		}
		got += len(m.GetFrame().GetData())
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	streamClose(t, st, c)
}
