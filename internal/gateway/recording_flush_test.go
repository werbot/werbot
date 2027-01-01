package gateway

import (
	"context"
	"log/slog"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/recorder"
)

// losingSpool is a spool that fails the chunks for which fail gives an error.
type losingSpool struct {
	*recorder.Spool
	fail func(seq int) error
}

func (s losingSpool) Append(id uuid.UUID, seq int, hash, gz []byte) error {
	if err := s.fail(seq); err != nil {
		return err
	}
	return s.Spool.Append(id, seq, hash, gz)
}

// recordTo makes the sessions of p record to sp, without being told of a lost chunk.
func recordTo(p *Pipeline, sp recorder.ChunkSink) {
	p.cfg.Recording = func(id uuid.UUID, cols, rows int, format string) RecordingSink {
		return recorder.New(id, cols, rows, sp, recorder.Options{Logger: slog.New(slog.DiscardHandler), Format: format})
	}
}

// A session that lost a chunk, its last or an earlier one, ends with recording_unavailable
// whatever ended it, and keeps its counters and its result. The log has the first reason.
func TestLostChunkIsTheEndReason(t *testing.T) {
	const enough = 100 << 10 // of output or lines: more than one chunk
	for name, lost := range map[string]int{"last chunk": 1, "earlier chunk": 0, "none": -1} {
		for _, shut := range []bool{false, true} {
			want := recorder.EndReasonRecordingUnavailable
			own := map[bool]string{false: "closed", true: "gateway_shutdown"}[shut]
			if lost < 0 {
				want = own
			}
			check := func(t *testing.T, e *pipeEnv, s *Session) *recorder.SessionResult {
				t.Helper()
				requireEnds(t, e.f, s.ID, want)
				if lost >= 0 {
					assert.Contains(t, e.log.String(), "session: the recording is not whole")
					assert.Contains(t, e.log.String(), "reason="+own)
				}
				r := endResult(s.ID)
				require.NotNil(t, r)
				return r
			}
			run := func(t *testing.T, e *pipeEnv, s *Session, serve func(s *Session)) {
				t.Helper()
				recorded := make(chan struct{})
				done := make(chan struct{})
				go func() {
					defer close(done)
					_ = e.p.Run(context.Background(), s, funcConn{typ: s.Resource.Type, kinds: []Kind{s.Kind}, serve: func(ctx context.Context, s *Session) error {
						serve(s)
						close(recorded)
						if shut {
							<-ctx.Done()
						}
						return nil
					}})
				}()
				<-recorded
				if shut {
					e.p.drain(0)
				}
				<-done
			}
			fail := func(seq int) error {
				if seq == lost {
					return syscall.ENOSPC
				}
				return nil
			}
			t.Run(name+"/recording/"+own, func(t *testing.T) {
				e := newPipeEnv(t, 10)
				recordTo(e.p, losingSpool{e.p.spool, fail})
				s := e.open(t, "fake", KindExec)
				s.Exec = &Exec{SetExitStatus: func(int) {}}
				run(t, e, s, func(s *Session) {
					s.Recording.Output(make([]byte, enough))
					s.Exec.SetExitStatus(3)
				})
				r := check(t, e, s)
				require.NotNil(t, r.ExitCode)
				assert.EqualValues(t, 3, *r.ExitCode)
			})
			t.Run(name+"/query log/"+own, func(t *testing.T) {
				e := newQuerylogEnv(t, nil)
				recordTo(e.p, losingSpool{e.p.spool, fail})
				s := openStream(t, e, "querylog")
				run(t, e, s, func(s *Session) {
					for range 2 { // each more than half a chunk
						_ = s.Recording.Event(string(make([]byte, enough/12)))
					}
				})
				assert.EqualValues(t, map[bool]int{false: 2, true: 1}[lost == 0], check(t, e, s).Queries, "the second line found the recording lost")
			})
		}
	}
}

// A stop that runs out of time leaves no end on the disk for a recording that lost its
// last part: the server then knows that the end is missing.
func TestDrainLeavesNoEndWithoutTail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newPipeEnv(t, 10)
		dir := t.TempDir()
		sp, err := recorder.OpenSpool(dir, e.f, recorder.SpoolOptions{}, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		e.p.spool = sp // nothing is delivered
		var tried atomic.Int32
		recordTo(e.p, losingSpool{sp, func(int) error { // a disk that takes too long
			tried.Add(1)
			time.Sleep(30 * time.Second)
			return nil
		}})
		c, _ := LookupConnector("blocker")
		for range 3 {
			s := e.open(t, "blocker", KindExec)
			s.Recording.Output([]byte("the last command"))
			go func() { _ = e.p.Run(t.Context(), s, c) }()
		}
		synctest.Wait()
		e.p.drain(0)
		require.EqualValues(t, 3, tried.Load(), "each session writes its rest")
		require.NoError(t, sp.Shutdown())
		time.Sleep(time.Minute)
		require.Empty(t, e.p.active.ids(), "all gave up")
		next, err := recorder.OpenSpool(dir, e.f, recorder.SpoolOptions{}, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		require.Empty(t, next.PendingEnds())
		require.NoError(t, next.Shutdown())
	})
}
