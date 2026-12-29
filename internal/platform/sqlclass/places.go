package sqlclass

import (
	"context"
	"math"
	"runtime"
	"runtime/debug"
	"time"
)

const (
	// DearMemory is the memory one text in DearPlaces may take its parser.
	DearMemory = 128 << 20
	// WaitLimit is how long a text waits for its places in all.
	WaitLimit = 10 * time.Second
	// longText is the longest text CheckLong lets through without a place.
	longText = 4 << 10
	// dearText is the most work, the bytes of a command times those of the patterns
	// it is compared with, that it lets through without one: about 0.02 s.
	dearText = 4_000_000
)

var (
	// Turns are the places of the texts a parser of any dialect is done with
	// soon, but not at once. Half of the CPUs stay free for shorter ones.
	Turns = NewQueue(max(1, runtime.GOMAXPROCS(0)/2), math.MaxInt)
	// DearPlaces are the places of the texts that may take a parser much time
	// or memory. One person has one: who comes next would wait for it.
	DearPlaces = NewQueue(dearCount(debug.SetMemoryLimit(-1), runtime.GOMAXPROCS(0)), 1)
)

// dearCount is how many of these texts are parsed at a time in a process with
// GOMEMLIMIT limit: as many as fit into an eighth of it, 256 MiB when none is
// set, on at most half of the CPUs, but always one.
func dearCount(limit int64, cpus int) int {
	total := int64(256 << 20)
	if limit != math.MaxInt64 {
		total = limit / 8
	}
	return max(1, min(int(total/DearMemory), cpus/2, 4))
}

// Long reports whether CheckLong waits with text, a command that is compared with
// patterns bytes of class rule patterns.
func Long(text string, patterns int) bool {
	return len(text) > longText || len(text)*patterns > dearText
}

// CheckLong calls check, which parses text, a command for a shell that person sent. One
// that is Long waits for one of the Turns, and a person has one at a time; false: it got
// none until ctx ended or WaitLimit was over.
func CheckLong(ctx context.Context, person, text string, patterns int, check func()) bool {
	if !Long(text, patterns) {
		check()
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, WaitLimit)
	defer cancel()
	return Turns.RunAlone(ctx, person, check)
}

// TryLong is CheckLong without the wait.
func TryLong(person, text string, patterns int, check func()) bool {
	if !Long(text, patterns) {
		check()
		return true
	}
	return Turns.TryAlone(person, check)
}
