package session

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"sync"
)

// readAhead is how many chunks of one recording ahead reads at once. A recording
// is many small objects, so on S3 the wait for each answer decides how long an
// export takes. A chunk has at most MaxChunkGz (128 KiB), 64 KiB as gateways make
// them. While it is read and opened it takes up to three times as much, so one
// Chunks needs less than 4 MiB, and 8 connections to the storage.
const readAhead = 8

// chunkRead returns chunk seq of a recording; its errors are those of
// chunkReader.read.
type chunkRead func(ctx context.Context, seq int) ([]byte, error)

// ahead returns a chunkRead for the chunks 0 to n-1, each asked for once and in
// order, that reads the next readAhead of them at the same time. An error comes
// when its chunk is asked for, whatever became of the later ones. ctx ends the
// reads; stop does too, and waits until none is left.
func (r *chunkReader) ahead(ctx context.Context, n int) (read chunkRead, stop func()) {
	type result struct {
		gz  []byte
		err error
	}
	ctx, cancel := context.WithCancel(ctx)
	var reads sync.WaitGroup
	var results [readAhead]chan result // that of chunk seq is at seq % readAhead
	start := func(seq int) {
		if seq >= n {
			return
		}
		out := make(chan result, 1) // nobody may ask for it any more
		results[seq%readAhead] = out
		reads.Go(func() {
			gz, err := r.readSafely(ctx, seq)
			out <- result{gz, err}
		})
	}
	for seq := range readAhead {
		start(seq)
	}
	read = func(_ context.Context, seq int) ([]byte, error) {
		got := <-results[seq%readAhead]
		if got.err == nil {
			start(seq + readAhead)
		}
		return got.gz, got.err
	}
	return read, func() { cancel(); reads.Wait() }
}

// errReadPanic is a panic while a chunk was read; the log has what it was.
var errReadPanic = errors.New("internal error while a chunk was read")

// readSafely is read for a goroutine of its own, where nobody else recovers a panic
// and it would end the server. An own bucket sends the answers that are read here.
func (r *chunkReader) readSafely(ctx context.Context, seq int) (gz []byte, err error) {
	defer func() {
		if p := recover(); p != nil {
			slog.ErrorContext(ctx, "recording: reading a chunk panicked", "org_id", r.orgID, "session_id", r.sessionID, "seq", seq, "panic", p, "stack", string(debug.Stack()))
			gz, err = nil, errReadPanic
		}
	}()
	return r.read(ctx, seq)
}
