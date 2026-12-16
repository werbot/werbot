package sdktest

import (
	"sync"

	"github.com/werbot/werbot/sdk/gateway"
)

// GateControl is a fake gateway.GateControl for SessionGate tests: it
// records the calls and hands the events of Send to the gate.
type GateControl struct {
	// Calls are the calls in order: "wait:<msg>", "start", "pause:<reason>",
	// "resume", "terminate:<reason>". Read it once Admit returned; Last
	// while it runs.
	Calls    []string
	Waitable bool // CanWait

	gateway.Implemented
	mu     sync.Mutex
	events chan gateway.GateEvent
}

var _ gateway.GateControl = (*GateControl)(nil)

// NewGateControl returns a GateControl that cannot wait, whose Events
// buffers 16 events.
func NewGateControl() *GateControl {
	return &GateControl{events: make(chan gateway.GateEvent, 16)}
}

func (c *GateControl) call(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Calls = append(c.Calls, s)
}

// Wait records "wait:<msg>".
func (c *GateControl) Wait(msg string) { c.call("wait:" + msg) }

// Start records "start".
func (c *GateControl) Start() { c.call("start") }

// Pause records "pause:<reason>".
func (c *GateControl) Pause(reason string) { c.call("pause:" + reason) }

// Resume records "resume".
func (c *GateControl) Resume() { c.call("resume") }

// Terminate records "terminate:<reason>".
func (c *GateControl) Terminate(reason string) { c.call("terminate:" + reason) }

// CanWait returns Waitable.
func (c *GateControl) CanWait() bool { return c.Waitable }

// Events delivers the events of Send.
func (c *GateControl) Events() <-chan gateway.GateEvent { return c.events }

// Send hands e to Events; it blocks while 16 events are unread.
func (c *GateControl) Send(e gateway.GateEvent) { c.events <- e }

// Close closes Events, as the end of the session does. Call it once.
func (c *GateControl) Close() { close(c.events) }

// Last is the last call; "" before any.
func (c *GateControl) Last() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.Calls) == 0 {
		return ""
	}
	return c.Calls[len(c.Calls)-1]
}
