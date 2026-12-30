package orglife

import (
	"fmt"
	"sync"
	"time"
)

// What an attempt at an export must do in every progressWindow while it goes through
// the recordings: one of them is enough. Many short recordings have few bytes, and of
// long ones only a few end. A long and quiet one has neither, only many small chunks: a
// gateway closes one after 10 seconds. An own bucket whose every answer takes the 5
// seconds that it may have gives fewer than progressChunks.
const (
	progressWindow     = 10 * time.Minute
	progressBytes      = 6 << 20
	progressRecordings = 100
	progressChunks     = 1000
)

// errStandsStill ends an attempt that did less than that.
var errStandsStill = fmt.Errorf("%w: neither %d MiB nor %d recordings nor %d chunks in %s", errTooSlow, progressBytes>>20, progressRecordings, progressChunks, progressWindow)

// exportProgress stops an attempt whose recordings stand still, so that a storage
// that hardly answers does not keep a worker for ExportTimeout. The bytes that are
// read and those that are stored count each for themselves: a recording is read as a
// whole before any of it is stored. A window ends as soon as enough was done in it.
//
// ponytail: a storage just above the limit keeps its worker for ExportTimeout; more
// workers would only move that.
type exportProgress struct {
	stop func() // the attempt

	mu                               sync.Mutex
	timer                            *time.Timer // of the window; nil: nobody watches
	read, stored, recordings, chunks int         // in the window
}

// watch begins the first window; end ends the last one.
func (p *exportProgress) watch() (end func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.timer = time.AfterFunc(progressWindow, p.stop)
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.timer.Stop()
		p.timer = nil
	}
}

// Write counts bytes of the archive that the storage took.
func (p *exportProgress) Write(b []byte) (int, error) {
	p.add(len(b), 0, 0, 0)
	return len(b), nil
}

func (p *exportProgress) add(stored, read, recordings, chunks int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.timer == nil {
		return
	}
	p.stored += stored
	p.read += read
	p.recordings += recordings
	p.chunks += chunks
	if max(p.stored, p.read) >= progressBytes || p.recordings >= progressRecordings || p.chunks >= progressChunks {
		p.stored, p.read, p.recordings, p.chunks = 0, 0, 0, 0
		p.timer.Reset(progressWindow)
	}
}
