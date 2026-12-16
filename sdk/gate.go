package sdk

import (
	"context"

	"github.com/werbot/werbot/sdk/gateway"
)

// SessionGate holds a session on the gateway until the module lets it
// through, and drives it while it runs (moderated sessions). The session a
// gate sees carries no Secret. Modules implement SessionGate: its method
// set is frozen in v1.
type SessionGate interface {
	// Feature gates the gate: the core asks it only while Feature is
	// enforced.
	Feature() Feature
	// Applies reports whether the gate governs s. The core asks after the
	// policy allowed s and before the server started it, so s.ID is zero.
	// A governed session is restricted: no file transfer, no port
	// forwarding, no bulk copy.
	Applies(s gateway.Session) bool
	// Admit decides s through ctl: Start, Wait or Terminate within 20 s,
	// then Pause, Resume or Terminate as Events come. It runs in its own
	// goroutine with the session's ctx, from the server's start of s on.
	// An error or a panic refuses s before it started and ends it after.
	// A nil return refuses s before Start; after Start s runs on, and
	// moderator commands to it fail.
	Admit(ctx context.Context, s gateway.Session, ctl gateway.GateControl) error
}
