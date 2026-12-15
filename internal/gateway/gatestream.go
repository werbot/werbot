package gateway

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync/atomic"

	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// pauser holds the traffic of a paused session: nil runs, otherwise a
// channel Resume closes.
type pauser struct{ ch atomic.Pointer[chan struct{}] }

// hold waits while the session is paused; ctx ends the wait. Its check
// inlines into every read and write of a gated session.
func (p *pauser) hold(ctx context.Context) error {
	if p.ch.Load() == nil {
		return nil
	}
	return p.wait(ctx)
}

// wait waits until the pause ends; ctx ends the wait.
func (p *pauser) wait(ctx context.Context) error {
	ch := p.ch.Load()
	if ch == nil {
		return nil
	}
	select {
	case <-*ch:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// pause sets the pause of gate i: the session is paused while any gate
// holds one, its idle limit held meanwhile. A terminal reads when the
// pause starts and ends, past the pause; the end before the held traffic.
func (g *gateRun) pause(i int, on bool, reason string) {
	g.mu.Lock()
	if g.stopped {
		g.mu.Unlock()
		return
	}
	was := slices.Contains(g.paused, true)
	g.paused[i] = on
	if on {
		g.reason = reason
	}
	now, term := slices.Contains(g.paused, true), g.term
	switch {
	case now && !was:
		if g.pz.ch.Load() == nil { // else a resume is still telling the terminal
			ch := make(chan struct{})
			g.pz.ch.Store(&ch)
		}
		g.unhold = g.holdIdle()
		g.notifyLocked("paused", "", reason)
		g.mu.Unlock()
		sayTo(term, pausedText(reason))
	case was && !now:
		g.unhold()
		g.unhold = nil
		g.notifyLocked("resumed", "", "")
		g.mu.Unlock()
		sayTo(term, "Session resumed")
		g.release()
	default:
		g.mu.Unlock()
	}
}

// release lets the held traffic run unless a gate paused the session again.
func (g *gateRun) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if slices.Contains(g.paused, true) {
		return
	}
	if ch := g.pz.ch.Swap(nil); ch != nil {
		close(*ch)
	}
}

// sayTo writes text to term; nil has no terminal yet.
func sayTo(term io.Writer, text string) {
	if term != nil {
		say(term, text)
	}
}

func pausedText(reason string) string { return "\nSession paused: " + reason }

// wrap holds the client side of s while it is paused: input after it is
// read, output before it is written. A stream keeps its CloseWrite. The
// terminal takes the pause texts from now on, past the pause.
func (g *gateRun) wrap(ctx context.Context, s *Session) {
	pz := &g.pz
	if t := s.Terminal; t != nil {
		g.mu.Lock()
		g.term = t.ReadWriter
		paused, reason := slices.Contains(g.paused, true), g.reason
		g.mu.Unlock()
		if paused {
			say(t.ReadWriter, pausedText(reason))
		}
		t.ReadWriter = pausedRW{pausedReader{t.ReadWriter, pz, ctx}, pausedWriter{t.ReadWriter, pz, ctx}}
	}
	if e := s.Exec; e != nil {
		e.Stdin = pausedReader{e.Stdin, pz, ctx}
		e.Stdout, e.Stderr = pausedWriter{e.Stdout, pz, ctx}, pausedWriter{e.Stderr, pz, ctx}
	}
	if st := s.Stream; st != nil {
		s.Stream = pausedStream(ctx, st, pz)
	}
}

// pausedReader holds what it read until the pause ends.
type pausedReader struct {
	io.Reader
	pz  *pauser
	ctx context.Context
}

func (p pausedReader) Read(b []byte) (int, error) {
	n, err := p.Reader.Read(b)
	if herr := p.pz.hold(p.ctx); herr != nil {
		return 0, herr
	}
	return n, err
}

// pausedWriter writes once the pause ends.
type pausedWriter struct {
	io.Writer
	pz  *pauser
	ctx context.Context
}

func (p pausedWriter) Write(b []byte) (int, error) {
	if err := p.pz.hold(p.ctx); err != nil {
		return 0, err
	}
	return p.Writer.Write(b)
}

type pausedRW struct {
	pausedReader
	pausedWriter
}

type pausedRWC struct {
	pausedRW
	io.Closer
}

type pausedRWCW struct {
	pausedRWC
	closeWriter
}

// pausedStream is st held by pz; it keeps the CloseWrite of st.
func pausedStream(ctx context.Context, st io.ReadWriteCloser, pz *pauser) io.ReadWriteCloser {
	rwc := pausedRWC{pausedRW{pausedReader{st, pz, ctx}, pausedWriter{st, pz, ctx}}, st}
	if cw, ok := st.(closeWriter); ok {
		return pausedRWCW{rwc, cw}
	}
	return rwc
}

// errNoGateListener refuses an event no gate of the session listens for.
var errNoGateListener = errors.New("no session gate listens")

// send hands e to every gate whose Admit still runs, blocking with ctx
// while one does not take it; with none it fails at once.
func (g *gateRun) send(ctx context.Context, e sdkgw.GateEvent) error {
	g.sendMu.RLock()
	defer g.sendMu.RUnlock()
	sent := false
	for i, ch := range g.events {
		if g.ctx.Err() != nil {
			break
		}
		select {
		case <-g.done[i]:
			continue
		default:
		}
		select {
		case ch <- e:
			sent = true
		case <-g.done[i]:
		case <-g.ctx.Done():
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	if !sent {
		return errNoGateListener
	}
	return nil
}
