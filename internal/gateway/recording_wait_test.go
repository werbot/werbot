package gateway

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/recorder"
)

// slowStore takes a chunk every 3 s.
type slowStore struct{ *fakeControl }

func (s slowStore) UploadChunk(ctx context.Context, id uuid.UUID, seq int, hash, gz []byte) error {
	select {
	case <-time.After(3 * time.Second):
		return s.fakeControl.UploadChunk(ctx, id, seq, hash, gz)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// While the output of a session waits for its upload, its input passes, and all that ends
// the session does so at once.
func TestWaitingSessionEnds(t *testing.T) {
	const limit = 4 << 20 // 1/64 of it is a chunk
	for name, tc := range map[string]struct {
		reason string
		end    func(e *pipeEnv, s *Session, leave context.CancelFunc)
	}{
		"kill":        {"terminated", func(e *pipeEnv, s *Session, _ context.CancelFunc) { e.p.active.Terminate(s.ID, "terminated") }},
		"access gone": {string(causeRevoked), func(e *pipeEnv, s *Session, _ context.CancelFunc) { e.p.active.cancel(s.ID, causeRevoked) }},
		"client left": {"closed", func(_ *pipeEnv, _ *Session, leave context.CancelFunc) { leave() }},
		"drain":       {"gateway_shutdown", func(e *pipeEnv, _ *Session, _ context.CancelFunc) { e.p.drain(0) }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newPipeEnv(t, 10)
				sp, err := recorder.OpenSpool(t.TempDir(), slowStore{e.f}, recorder.SpoolOptions{Limit: limit}, slog.New(slog.DiscardHandler))
				require.NoError(t, err)
				run, stop := context.WithCancel(t.Context())
				stopped := make(chan struct{})
				go func() { defer close(stopped); _ = sp.Run(run) }()
				defer func() { stop(); <-stopped }()
				e.p.spool, e.p.cfg.Recording = sp, e.p.spoolRecording
				s := e.open(t, "blocker", KindExec)
				s.Exec = &Exec{SetExitStatus: func(int) {}}
				ctx, leave := context.WithCancel(t.Context())
				defer leave()
				var rec RecordingSink
				done := make(chan time.Time, 1)
				go func() {
					_ = e.p.Run(ctx, s, funcConn{typ: "blocker", kinds: []Kind{KindExec}, serve: func(ctx context.Context, s *Session) error {
						rec = s.Recording
						b := make([]byte, 32<<10)
						for ctx.Err() == nil {
							_, _ = rand.Read(b)
							s.Recording.Output(b)
						}
						return errors.New("over")
					}})
					done <- time.Now()
				}()
				time.Sleep(10 * time.Second)
				synctest.Wait()
				require.Greater(t, sp.Pending(s.ID), int64(limit*9/10), "the output waits")

				start := time.Now()
				rec.Input([]byte("a key"))
				require.Zero(t, time.Since(start), "the input does not wait")
				require.Empty(t, done)
				tc.end(e, s, leave)
				require.Zero(t, (<-done).Sub(start))
				require.LessOrEqual(t, sp.Pending(s.ID), int64(limit))
				time.Sleep(5 * time.Minute)
				require.Equal(t, []string{tc.reason}, e.f.endsOf(s.ID))
			})
		})
	}
}
