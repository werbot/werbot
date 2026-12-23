package kubeproxy

import (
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

// PassFrames checks what a client sends that opens three streams, or what a cluster
// sends that has two outputs, streams 1 and 3, and the status, stream 5.
func PassFrames(client bool) func(p []byte) (int, error) {
	f := newSPDYFrames(client, 3)
	f.left = map[uint32]int64{1: clusterSends[chanStdout], 3: clusterSends[chanStderr], 5: clusterSends[chanError]}
	return f.pass
}

// ReadStatus is readStatus.
var ReadStatus = readStatus
