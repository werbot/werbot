package kubeproxy

import (
	"errors"
	"io"
	"testing"
	"time"
)

// SetAccountDir makes dir the directory of the pod's service account in t.
func SetAccountDir(t testing.TB, dir string) {
	old := accountDir
	accountDir = dir
	t.Cleanup(func() { accountDir = old })
}

// PodStreamOf is podStreamOf.
var PodStreamOf = podStreamOf

// SetStreamTimes makes the bounds of streams short in t; 0 leaves one as it is.
// The streams of t must be over when it ends.
func SetStreamTimes(t testing.TB, stall, beat, wait time.Duration) {
	for v, d := range map[*time.Duration]time.Duration{&stallLimit: stall, &beatEvery: beat, &streamsWait: wait, &upgradeWait: wait} {
		if old := *v; d > 0 {
			*v = d
			t.Cleanup(func() { *v = old })
		}
	}
}

// SetEndGrace makes endGrace d in t.
func SetEndGrace(t testing.TB, d time.Duration) {
	old := endGrace
	endGrace = d
	t.Cleanup(func() { endGrace = old })
}

// StatusOf is statusOf.
var StatusOf = statusOf

// MaxClusterData is maxSPDYClusterData.
const MaxClusterData = maxSPDYClusterData

// PassFrames is what the package reads of r, and the data that waits then, of a client
// that opens three streams, or of a cluster that has two outputs, streams 1 and 3, and the
// status, stream 5. It is refused at a frame the gateway does not take.
func PassFrames(client bool, r io.Reader) (passed []byte, data map[uint32][][]byte, refused bool) {
	f := newSPDYFrames(client, 3, newShare(make(chan struct{})))
	f.left = map[uint32]int64{1: clusterSends[chanStdout], 3: clusterSends[chanStderr], 5: clusterSends[chanError]}
	passed, err := io.ReadAll(readerFunc(func(p []byte) (int, error) { return f.read(r, p) }))
	return passed, f.held.waiting, errors.Is(err, errSPDYFrame)
}

// QuietOf reads what a cluster sends on its stdout, stream 1, whose data nobody takes, and
// gives quiet, until closed is.
func QuietOf(r io.Reader, closed chan struct{}) (quiet func() bool) {
	f := newSPDYFrames(false, 1, newShare(closed))
	f.ids, f.left = []uint32{1}, map[uint32]int64{1: clusterSends[chanStdout]}
	go io.Copy(io.Discard, readerFunc(func(p []byte) (int, error) { return f.read(r, p) })) //nolint:errcheck // ends with r
	return f.quiet
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// EndedAfter is how many streams a side is known to have ended after it did so n times
// with each of two.
func EndedAfter(n int) int {
	f := newSPDYFrames(false, 2, nil)
	f.ids = []uint32{1, 3}
	for range n {
		_ = f.command(spdyRstStream, 1)
		_ = f.command(spdyRstStream, 3)
	}
	return len(f.ended)
}

// Bounds of what waits unread.
const (
	MaxHeld  = maxHeld
	FreeHeld = freeHeld
)

// SetHeld gives the commands of t a budget of limit over what each may hold in any case,
// of which used is taken.
func SetHeld(t testing.TB, limit int64) (used func() int64) {
	old, own := heldOver, &budget{limit: limit}
	heldOver = own
	t.Cleanup(func() { heldOver = old })
	return own.used.Load
}

// HeldBy is how many sides of commands hold more than each may in any case.
func HeldBy() int {
	heldOver.watch.mu.Lock()
	defer heldOver.watch.mu.Unlock()
	return len(heldOver.watch.live)
}

// ReadStatus is readStatus.
var ReadStatus = readStatus

// TakeAfterEnd takes n bytes for a command that is over.
func TakeAfterEnd(n int64) error {
	closed := make(chan struct{})
	close(closed)
	s := newShare(closed)
	s.drop()
	return s.take(n)
}

// TakeUntilFull is how many frames of n bytes one side of a command may hold.
func TakeUntilFull(n int64) (frames int) {
	s := newShare(make(chan struct{}))
	defer s.drop()
	for {
		if ok, _ := s.try(n); !ok {
			return frames
		}
		frames++
	}
}
