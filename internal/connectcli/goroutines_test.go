package connectcli

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// goroutines are the stacks of all goroutines by their numbers, which Go never
// gives twice.
func goroutines() map[string]string {
	buf := make([]byte, 1<<20)
	all := map[string]string{}
	for g := range strings.SplitSeq(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		number, _, _ := strings.Cut(strings.TrimPrefix(g, "goroutine "), " ")
		all[number] = g
	}
	return all
}

// serving waits until Run serves its TCP port and returns the goroutines of
// that moment. The line on stdout comes too early for that: Run starts the
// goroutines of the port and of its link after it, and they stay.
func serving(t *testing.T) map[string]string {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		all, port, link := goroutines(), false, false
		for _, g := range all {
			port = port || strings.Contains(g, "connectcli.(*binding).serveTCP(")
			link = link || strings.Contains(g, "connectcli.(*link).run.func1(")
		}
		if port && link {
			return all
		}
		require.True(t, time.Now().Before(end), "Run does not serve: port %t, link %t", port, link)
	}
}

// noneLeft waits until no goroutine runs that is not in base. It polls by
// itself: assert.Eventually has goroutines of its own.
func noneLeft(t *testing.T, base map[string]string) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var left []string
		for number, g := range goroutines() {
			if _, ok := base[number]; !ok {
				left = append(left, g)
			}
		}
		if len(left) == 0 {
			return
		}
		if time.Now().After(end) {
			assert.Fail(t, "goroutines are left", strings.Join(left, "\n\n"))
			return
		}
	}
}
