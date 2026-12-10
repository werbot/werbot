package pgconnector

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/werbot/werbot/internal/gateway"
)

// GateWait shows the client of s msg as a NOTICE. PreSession left the
// client's StartupMessage unread (its State), so the client waits for its
// login: the first wait accepts it (accepted, s.GateHeld) and Serve later
// sends the rest of the start; libpq and pgx take a notice there.
func (Connector) GateWait(_ context.Context, s *gateway.Session, msg string) error {
	var b []byte
	if !s.GateHeld {
		m, ok := s.PreSession.(*pgproto3.StartupMessage)
		if !ok {
			return errNoStartup
		}
		b = accepted(m)
		s.GateHeld = true
	}
	_, err := s.Stream.Write(append(b, notice("NOTICE", "00000", msg)...))
	return err
}

// errNoStartup is a GateWait on a session whose PreSession did not run.
var errNoStartup = errors.New("postgres: gate wait without a pre-session")

// GateRefuse refuses the client of s with FATAL 42501 "werbot: msg", held
// or not; the pipeline then ends the stream.
func (Connector) GateRefuse(_ context.Context, s *gateway.Session, msg string) error {
	_ = refuse(s.Stream, gatewayPrefix+" "+msg)
	return nil
}
