package gateway

import "github.com/google/uuid"

// Session kinds: what a session serves (Session.Kind, Resource.Kinds).
const (
	KindTerminal = "terminal"
	KindExec     = "exec"
	KindStream   = "stream"
	KindDatagram = "datagram"
	KindHTTP     = "http"
)

// Types of a GateEvent.
const (
	GateJoined    = "joined"    // a moderator joined the session
	GateLeft      = "left"      // a moderator left it
	GatePause     = "pause"     // a moderator asks to pause it
	GateResume    = "resume"    // a moderator asks to resume it
	GateTerminate = "terminate" // a moderator asks to end it
)

// GateEvent is what a moderator did in a gated session.
type GateEvent struct {
	Type   string    // GateJoined, GateLeft, GatePause, GateResume or GateTerminate
	UserID uuid.UUID // the moderator
	Login  string    // the moderator's login
	Reason string    // the moderator's reason of a pause or an end
}

// GateControl is how a session gate (sdk.SessionGate) drives its session.
// Only the core implements GateControl: a minor release may add methods to
// it.
type GateControl interface {
	// Wait shows msg to the client while the session waits for the gate; a
	// later call replaces it. On a session that cannot wait (CanWait false)
	// it is Terminate(msg).
	Wait(msg string)
	// Start lets the session through: it reaches the target once every gate
	// that applies to it started it. A second call does nothing.
	Start()
	// Pause holds the client's input and the target's output until Resume;
	// while any gate holds a pause the session stays paused. A second call
	// does nothing.
	Pause(reason string)
	// Resume ends the pause of this gate.
	Resume()
	// Terminate refuses the session with reason before it started and ends
	// it after.
	Terminate(reason string)
	// CanWait reports whether the client can be shown a wait: a terminal,
	// or a database stream whose protocol can tell the client to wait.
	CanWait() bool
	// Events delivers what moderators do in the session; it is closed when
	// the session ends.
	Events() <-chan GateEvent
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}
