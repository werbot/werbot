package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/gliderlabs/ssh"
)

// HeldText is what a server answers its gateways while it is held, that is until its
// operator confirms the installation. The user reads it in place of a new session.
const HeldText = "Werbot is waiting for its operator to confirm this installation, contact your administrator"

// heldClosed is what the user of an open session reads when the hold ends it.
const heldClosed = "Session closed: " + HeldText

// errHeld is the ErrNotReady of a gateway whose server is held.
var errHeld = fmt.Errorf("%w: %s", ErrNotReady, HeldText)

// errStaleHeld is causeStale of a session that a held server ends: its user is told why.
var errStaleHeld = fmt.Errorf("%w: %s", causeStale, HeldText)

// heldRetry is the longest pause between two tries of the tunnel while a confirmation
// still comes in time for the open sessions.
const heldRetry = 5 * time.Second

// farewellLimit is how long the text may hold up the end of a session.
const farewellLimit = time.Second

// isHeld reports whether err is the refusal of a held server. Only this one text of the
// server reaches a user.
func isHeld(err error) bool {
	ce, ok := errors.AsType[*connect.Error](err)
	return ok && ce.Code() == connect.CodeUnavailable && ce.Message() == HeldText
}

// Held reports whether the server refused the last stream because it is held. A snapshot
// or any other error of the tunnel ends it.
func (c *tunnelClient) Held() bool { return c.held.Load() }

// longestPause caps the pause before the next stream.
func (c *tunnelClient) longestPause() time.Duration {
	if c.held.Load() && time.Since(*c.downAt.Load()) < StaleAfter {
		return min(c.backoffMax, heldRetry)
	}
	return c.backoffMax
}

// whyNotReady is err, or errHeld for an ErrNotReady of a held server.
func (p *Pipeline) whyNotReady(err error) error {
	if errors.Is(err, ErrNotReady) && p.ctl.Held() {
		return errHeld
	}
	return err
}

// staleCause is why a session without a tunnel ends once StaleAfter is over, nil when it
// goes on: a held server ends every one, any other outage those of a strict organization.
func (p *Pipeline) staleCause() error {
	switch {
	case p.ctl.Held():
		return errStaleHeld
	case p.ctl.Policy().LockMode() == "strict":
		return causeStale
	}
	return nil
}

// closedText is what a terminal reads once its session ended with reason under ctx, ""
// for nothing.
func closedText(ctx context.Context, reason string) string {
	if errors.Is(context.Cause(ctx), errStaleHeld) {
		return heldClosed
	}
	return closeText[reason]
}

// OnFarewell has Farewell call say. It may run while the connector serves and must return
// once the client's stream is closed.
func (s *Session) OnFarewell(say func(text string)) { s.farewell.Store(&say) }

// Farewell tells the client text in the protocol of the session, if the connector can.
func (s *Session) Farewell(text string) {
	if say := s.farewell.Load(); say != nil {
		(*say)(text)
	}
}

// tellHeld is cancel, which for errStaleHeld first tells the client of s why, for at most
// farewellLimit: a connector closes the client's side as soon as ctx ends. It never
// blocks. Run tells a terminal afterwards, as for every other cause. Call it before the
// streams of s are wrapped.
func (s *Session) tellHeld(ctx context.Context, cancel context.CancelCauseFunc) context.CancelCauseFunc {
	stderr := s.clientStderr(ctx)
	return func(cause error) {
		if !errors.Is(cause, errStaleHeld) || s.Terminal != nil || ctx.Err() != nil {
			cancel(cause)
			return
		}
		late := time.AfterFunc(farewellLimit, func() { cancel(cause) })
		go func() {
			defer late.Stop()
			say(stderr, heldClosed)
			s.Farewell(heldClosed)
			cancel(cause)
		}()
	}
}

// oneWriter lets the text in between two writes of the connector: all writers of the stderr
// of an SSH channel share one packet buffer.
type oneWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (o *oneWriter) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.w.Write(p)
}

// clientStderr is where the client of s reads messages beside its data: the stderr of a
// command, which s shares from now on, or of a channel of our own SSH client, else nowhere.
func (s *Session) clientStderr(ctx context.Context) io.Writer {
	if s.Exec != nil && s.Exec.Stderr != nil {
		s.Exec.Stderr = &oneWriter{w: s.Exec.Stderr}
		return s.Exec.Stderr
	}
	// PuTTY hands the stderr of a forwarded channel to the local program, as data of the target
	if v, _ := ctx.Value(ssh.ContextKeyClientVersion).(string); !strings.HasPrefix(v, "SSH-2.0-Werbot_") {
		return io.Discard
	}
	var client any = s.Stream
	switch c := client.(type) {
	case replayStreamCW:
		client = c.WriteCloser
	case replayStream:
		client = c.WriteCloser
	}
	if d, ok := s.Datagram.(*channelDatagrams); ok {
		client = d.ch
	}
	if ch, ok := client.(interface{ Stderr() io.ReadWriter }); ok {
		return ch.Stderr()
	}
	return io.Discard
}
