package session_test

import (
	"bytes"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// panicBody is an answer that breaks its reader.
type panicBody struct{ io.ReadCloser }

func (panicBody) Read([]byte) (int, error) { panic("broken answer") }

// TestChunksReadPanics: a panic while a chunk is read is the error of that chunk and
// does not end the server. The log has it with its stack and nothing of the
// recording; the caller learns that the storage failed.
func TestChunksReadPanics(t *testing.T) {
	var logs bytes.Buffer
	var mu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(syncWriter{&mu, &logs}, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	e := newRecEnv(t)
	want := e.keeps(t, 30)
	stored := e.store.RecordingStore
	for name, broken := range map[string]func() (io.ReadCloser, error){
		"request": func() (io.ReadCloser, error) { panic("broken answer") },
		"body":    func() (io.ReadCloser, error) { return panicBody{io.NopCloser(strings.NewReader(""))}, nil },
	} {
		t.Run(name, func(t *testing.T) {
			e.store.RecordingStore = stored
			e.delayed().answer = func(seq int) (io.ReadCloser, error) {
				if seq == 5 {
					return broken()
				}
				return nil, nil
			}
			mu.Lock()
			logs.Reset()
			mu.Unlock()
			got, err := e.chunks(t, e.f.OrgID)
			assert.Equal(t, want[:5], got)
			require.ErrorIs(t, err, apperr.ErrUnavailable)
			assert.NotContains(t, err.Error(), "broken answer")
			mu.Lock()
			defer mu.Unlock()
			for _, part := range []string{"broken answer", e.sid.String(), e.f.OrgID.String(), "seq=5", "chunkReader"} {
				assert.Contains(t, logs.String(), part)
			}
			assert.NotContains(t, logs.String(), want[5])
		})
	}
	e.store.RecordingStore = stored
	got, err := e.chunks(t, e.f.OrgID)
	require.NoError(t, err, "control")
	assert.Equal(t, want, got)
}
