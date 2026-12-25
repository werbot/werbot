package gateway

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/recorder"
	"github.com/werbot/werbot/sdk"
)

// loseRecordings makes the recordings of p fail once they are stored; the spool
// notes it.
func loseRecordings(p *Pipeline) *countingSpool {
	spool := &countingSpool{}
	p.cfg.Recording = func(id uuid.UUID, cols, rows int, format string) RecordingSink {
		return recorder.New(id, cols, rows, spool, recorder.Options{Terminate: func(id uuid.UUID, reason string) {
			spool.failed.Store(true)
			p.active.Terminate(id, reason)
		}, Logger: slog.New(slog.DiscardHandler), Format: format})
	}
	return spool
}

// lateClient counts what it gets before the recording failed and after it.
type lateClient struct {
	spool        *countingSpool
	before, late int
}

func (c *lateClient) Write(p []byte) (int, error) {
	if c.spool.failed.Load() {
		c.late += len(p)
	} else {
		c.before += len(p)
	}
	return len(p), nil
}

// Once the recording of a filtered session failed, its client gets nothing more:
// not the output it failed on, nor the tail the filter holds.
func TestFilterPassesNothingUnrecorded(t *testing.T) {
	line := append(bytes.Repeat([]byte("x"), 1<<10), "\ntail"...)
	flood := func(w io.Writer, c *lateClient) { // until it is refused, or c got what it must not
		for err := error(nil); err == nil && c.late == 0; {
			_, err = w.Write(line)
		}
	}
	check := func(t *testing.T, c *lateClient) {
		t.Helper()
		assert.Positive(t, c.before, "positive control: recorded, not yet stored")
		assert.Zero(t, c.late)
	}
	for _, kind := range []Kind{KindExec, KindTerminal} {
		t.Run(string(kind), func(t *testing.T) {
			e, _, _ := digitEnv(t, true)
			c := &lateClient{spool: loseRecordings(e.p)}
			s, err := e.p.Open(t.Context(), e.cmdReq("fake", kind, ""))
			require.NoError(t, err)
			if kind == KindExec {
				s.Exec = &Exec{Stdin: strings.NewReader(""), Stdout: c, Stderr: io.Discard, SetExitStatus: func(int) {}}
			} else {
				s.Terminal = &Terminal{ReadWriter: readWriter{strings.NewReader(""), c}, SetExitStatus: func(int) {}}
			}
			conn := funcConn{typ: "fake", kinds: []Kind{kind}, serve: func(_ context.Context, s *Session) error {
				if s.Exec != nil {
					flood(s.Exec.Stdout, c)
				} else {
					flood(s.Terminal, c)
				}
				check(t, c) // before a terminal reads why it was closed
				return nil
			}}
			require.NoError(t, e.p.Run(t.Context(), s, conn))
			assert.Equal(t, recorder.EndReasonRecordingUnavailable, e.onlyEnd(t).reason)
			if kind == KindExec {
				check(t, c)
			}
		})
	}
	t.Run("child", func(t *testing.T) {
		e := newChildEnv(t)
		spy := &filterSpy{}
		spy.set(func(context.Context) (sdk.SessionFilter, error) { return &digitFilter{}, nil })
		e.p.cfg.Runtime = NewRuntime(e.reg, slog.New(slog.DiscardHandler))
		e.p.cfg.Runtime.AddOutputFilter(spy.filter())
		c := &lateClient{spool: loseRecordings(e.p)}
		_, s, end, err := e.parent.Child(t.Context(), ChildRequest{Kind: KindExec, Command: "id", Stdout: c})
		require.NoError(t, err)
		flood(s.Exec.Stdout, c)
		end(nil)
		check(t, c)
		requireEnds(t, e.f, s.ID, recorder.EndReasonRecordingUnavailable)
	})
}
