package recorder_test

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway/recorder"
)

// A write that filled a chunk waits, outside the lock: what else the session records goes
// on meanwhile. A chunk of the timer or of Flush makes nobody wait.
func TestRecorderWaits(t *testing.T) {
	big := make([]byte, 100<<10)
	for name, tc := range map[string]struct {
		format string
		write  func(r *recorder.Recorder)
	}{
		"output": {"", func(r *recorder.Recorder) { r.Output(big) }},
		"input":  {"", func(r *recorder.Recorder) { r.Input(big) }},
		"event":  {connector.RecordQuerylog, func(r *recorder.Recorder) { _ = r.Event(string(big)) }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var r *recorder.Recorder
				waits := 0
				r = recorder.New(uuid.New(), 0, 0, &memSink{}, recorder.Options{Format: tc.format, Wait: func(uuid.UUID) {
					waits++
					r.Marker("beside") // hangs under the lock
				}})
				tc.write(r)
				require.Equal(t, 1, waits)
				time.Sleep(recorder.FlushInterval)
				synctest.Wait()
				require.NoError(t, r.Flush())
				require.Equal(t, 1, waits)
			})
		})
	}
}
