package console

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

// Whatever is typed or pasted behind a line that is refused, in whatever pieces it comes,
// nothing of the line or of the rest runs, neither before the Ctrl-C nor with the next Enter
// nor from the history.
func TestConsoleRefusedLineRunsNothing(t *testing.T) {
	text := []string{"b", "é", "語", "\ufffd", "rm x"}
	keys := append([]string{"\x7f", "\x17", "\x15", "\x1b[D", "\x10", "\r", "\r"}, text...)
	for line, end := range map[string]string{ // what refuses the line behind some text
		strings.Repeat("a", maxLineBytes): "b",  // one key too much
		"echo \u0085":                     "\r", // a control character
	} {
		for seed := range uint64(150) {
			r := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // repeatable test input
			some := func(from []string, n int) string {
				var b strings.Builder
				for range n {
					b.WriteString(from[r.IntN(len(from))])
				}
				return b.String()
			}
			rest := some(text, r.IntN(4)) + end + some(keys, r.IntN(12)) + "\r"
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, nil, nil).run()
				h.typ(line[:len(line)-1])
				for left := line[len(line)-1:] + rest; left != ""; {
					n := max(1+r.IntN(len(left)), r.IntN(len(left)+1))
					h.typ(left[:n])
					left = left[n:]
				}
				h.endsWith(refusal)
				h.typ("\x03", "\r")
				require.Empty(t, h.commands(), fmt.Sprintf("%.6q… %q", line, rest))
				h.typ("\x10\x10", "\r") // nor from the history
				require.Empty(t, h.commands(), fmt.Sprintf("history: %.6q… %q", line, rest))
				h.typ("\x03", "ls\r")
				require.Equal(t, []string{"ls"}, h.commands())
				require.NoError(t, h.kb.Close())
				require.NoError(t, h.ended())
			})
		}
	}
}
