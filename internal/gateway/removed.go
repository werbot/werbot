package gateway

import (
	"errors"
	"time"

	"connectrpc.com/connect"
)

const causeRemoved endCause = "gateway_removed"

// noInstance reports whether err is the answer of the server that it read its database and
// has no such instance (tunnel.authError). Every other refusal, also one with the same
// code, may be of a proxy, or pass.
func noInstance(err error) bool {
	ce, ok := errors.AsType[*connect.Error](err)
	return ok && ce.Code() == connect.CodeUnauthenticated && ce.Message() == "gateway instance does not exist" && connect.IsWireError(err)
}

// removedSince is when the server first said that the instance does not exist, zero while
// it has not or once a snapshot came after that.
type removedSince time.Time

// ended notes the end of a stream with err, got: it brought a snapshot, and reports
// whether the server has said for at least after that the instance does not exist. An
// error that says nothing about the instance changes nothing.
func (s *removedSince) ended(err error, got bool, now time.Time, after time.Duration) bool {
	if got {
		*s = removedSince{}
	}
	if !noInstance(err) {
		return false
	}
	if time.Time(*s).IsZero() {
		*s = removedSince(now)
	}
	return now.Sub(time.Time(*s)) >= after
}

// instanceRemoved ends every session: the server has no instance any more that could run
// them, or take their ends and recordings.
func (p *Pipeline) instanceRemoved() {
	if n := p.active.TerminateAll(string(causeRemoved)); n > 0 {
		p.log.Error("the server has removed this gateway instance: sessions terminated, their ends and recordings stay in the spool", "sessions", n)
	}
}
