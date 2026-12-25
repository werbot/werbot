package gateway

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/recorder"
)

// A child whose recording fails is cut and tells why; its parent goes on.
func TestChildEndsWhenRecordingFails(t *testing.T) {
	e := newChildEnv(t)
	record := e.p.cfg.Recording
	e.p.cfg.Recording = func(id uuid.UUID, cols, rows int, format string) RecordingSink {
		if id == e.parent.ID {
			return record(id, cols, rows, format)
		}
		return recorder.New(id, cols, rows, brokenSpool{}, recorder.Options{Terminate: e.p.active.Terminate, Logger: slog.New(slog.DiscardHandler), Format: format})
	}
	var out syncBuffer
	ctx, s, end := e.child(t, &out)
	_, err := s.Exec.Stdout.Write([]byte("ok"))
	require.NoError(t, err, "positive control: recorded, not yet stored")
	_, _ = s.Exec.Stdout.Write(bytes.Repeat([]byte("x"), 2*recorder.MaxChunkRaw))
	endsWithin(ctx, t)
	assert.EqualError(t, context.Cause(ctx), recorder.EndReasonRecordingUnavailable)
	_, err = s.Exec.Stdout.Write([]byte("unrecorded"))
	require.Error(t, err)
	assert.NotContains(t, out.String(), "unrecorded")
	end(nil)
	requireEnds(t, e.f, s.ID, "recording_unavailable")
	assert.Equal(t, http.StatusOK, getPath(e.parent.HTTP.Handler, "/").Code, "the parent goes on")
}

// Once the recording of a child failed not a byte passes, to the client or to the
// command: the write or read that made it fail does not either.
func TestChildPassesNothingUnrecorded(t *testing.T) {
	for name, pass := range map[string]func(s *Session, p []byte) error{
		"to the client":  func(s *Session, p []byte) error { _, err := s.Exec.Stdout.Write(p); return err },
		"to the command": func(s *Session, p []byte) error { _, err := s.Exec.Stdin.Read(p); return err },
	} {
		t.Run(name, func(t *testing.T) {
			e := newChildEnv(t)
			for range 50 {
				spool := &countingSpool{}
				e.p.cfg.Recording = func(id uuid.UUID, cols, rows int, format string) RecordingSink {
					return recorder.New(id, cols, rows, spool, recorder.Options{Terminate: func(id uuid.UUID, reason string) {
						spool.failed.Store(true)
						e.p.active.Terminate(id, reason)
					}, Logger: slog.New(slog.DiscardHandler), Format: format})
				}
				var late atomic.Int64 // bytes the client got after the failure
				_, s, end, err := e.parent.Child(t.Context(), ChildRequest{Kind: KindExec, Command: "id", Stdin: zeros{},
					Stdout: writerFunc(func(p []byte) (int, error) {
						if spool.failed.Load() {
							late.Add(int64(len(p)))
						}
						return len(p), nil
					})})
				require.NoError(t, err)
				passed, b := 0, make([]byte, 1<<10)
				for err == nil {
					if err = pass(s, b); err == nil {
						passed++
						assert.False(t, spool.failed.Load(), "a call that passed after the failure")
					}
					if t.Failed() {
						break
					}
				}
				assert.Positive(t, passed, "positive control: recorded, not yet stored")
				assert.Zero(t, late.Load())
				end(nil)
				requireEnds(t, e.f, s.ID, recorder.EndReasonRecordingUnavailable)
			}
		})
	}
}

// writerFunc is a func as an io.Writer.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// countingSpool stores nothing and notes that the recorder knows.
type countingSpool struct {
	brokenSpool
	failed atomic.Bool
}

// zeros is an input without end.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) { return len(p), nil }

// brokenSpool stores nothing.
type brokenSpool struct{}

func (brokenSpool) Append(uuid.UUID, int, []byte, []byte) error { return errors.New("disk full") }
func (brokenSpool) Close(uuid.UUID) error                       { return nil }

// An open child holds the idle limit of its parent; its end counts as activity.
func TestParentHeldWhileChildOpen(t *testing.T) {
	e := newChildEnv(t)
	c := e.p.active.countersOf(e.parent.ID)
	idle := func() bool {
		e.p.active.mu.Lock()
		defer e.p.active.mu.Unlock()
		tr := e.p.active.sessions[e.parent.ID]
		return tr.idledOut(c.started.Add(time.Duration(c.last.Load()) + HTTPIdleTimeout))
	}
	require.True(t, idle(), "positive control: the parent idles without a child")
	_, _, first := e.child(t, &syncBuffer{})
	_, _, second := e.child(t, &syncBuffer{})
	assert.False(t, idle())
	first(nil)
	assert.False(t, idle(), "another child is open")
	last := c.last.Load()
	second(nil)
	assert.Greater(t, c.last.Load(), last)
	assert.True(t, idle())

	e.ctl.err = errors.New("refused")
	_, _, _, err := e.parent.Child(t.Context(), ChildRequest{Kind: KindExec, Command: "id"})
	require.Error(t, err)
	assert.True(t, idle(), "a refused child holds nothing")
}

// panicWriter is a client writer with a bug.
type panicWriter struct{}

func (panicWriter) Write([]byte) (int, error) { panic("writer bug") }

// A panic in the code that serves a child ends only that child, also when it
// happens where the pipeline writes to the client.
func TestChildPanicContained(t *testing.T) {
	e := newChildEnv(t)
	var s *Session
	theWebHandler.mu.Lock()
	theWebHandler.onServe = func(r *http.Request) {
		if r.URL.Path != "/boom" {
			return
		}
		var err error
		if _, s, _, err = e.parent.Child(r.Context(), ChildRequest{Kind: KindExec, Command: "id"}); err == nil {
			panic("serving bug")
		}
	}
	theWebHandler.mu.Unlock()
	t.Cleanup(func() { theWebHandler.mu.Lock(); theWebHandler.onServe = nil; theWebHandler.mu.Unlock() })
	assert.PanicsWithValue(t, "serving bug", func() { getPath(e.parent.HTTP.Handler, "/boom") }) // net/http recovers it
	requireEnds(t, e.f, s.ID, "closed")

	_, s, end, err := e.parent.Child(t.Context(), ChildRequest{Kind: KindTerminal, Command: "sh", Stdout: panicWriter{}})
	require.NoError(t, err)
	_, err = s.Terminal.Write([]byte("x"))
	require.ErrorContains(t, err, "writer bug")
	e.p.active.Terminate(s.ID, "terminated") // the pipeline tells the terminal why
	end(nil)
	requireEnds(t, e.f, s.ID, "terminated")
	assert.Equal(t, http.StatusOK, getPath(e.parent.HTTP.Handler, "/").Code, "the parent goes on")
	assert.True(t, slices.Contains(e.p.active.ids(), e.parent.ID))
}
