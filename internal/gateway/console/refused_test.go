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
	keys := append([]string{"\x7f", "\x17", "\x15", "\x04", "\x1b[D", "\x10", "\r", "\r"}, text...)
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

// A line with a byte that is not UTF-8, or with U+FFFD, which stands for one, is refused whole:
// it never runs without the byte, and neither does what is pasted behind it.
func TestConsoleInvalidByteRefusesLine(t *testing.T) {
	long := strings.Repeat("a", 255) // the line editor reads 256 bytes at a time
	for name, keys := range map[string][]string{
		"start":                   {"\xe9rm x\r"},
		"middle":                  {"rm caf\xe9/x\r"},
		"end":                     {"rm caf\xe9\r"},
		"replacement character":   {"rm caf\ufffd/x\r"},
		"key by key":              {"r", "m", " ", "\xe9", "x", "\r"},
		"cut character, then end": {"rm caf\xc3", "\r"},
		"rest of a character":     {"rm caf", "\xa9/x\r"},
		"character cut by marker": {"rm caf\xc3\x1b[200~\xa9/x\r"},
		"deleted again":           {"rm caf\xe9\x7f\x7f\r"},
		"in an escape sequence":   {"rm caf\x1b[\xe9D/x\r"},
		"behind a full read":      {long + "\xe9x\r"},
		"rest of a paste":         {"\x1b[200~rm caf\xe9/x\rrm y\rrm z\r\x1b[201~", "\r"},
		"many":                    {"rm \xe9\xe9\ufffd\xe9x\rrm y\r"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, nil, nil).run()
				h.typ(keys...)
				h.endsWith(refusal)
				h.typ("\x03")
				h.endsWith(refusal + "[1] alice@db:~$ ")
				h.typ("\r", "\x10\r") // nor with the next Enter, nor from the history
				require.Empty(t, h.commands())
				_, _, markers, _ := h.rec.snapshot()
				require.Empty(t, markers)
				h.typ("ls\r")
				require.Equal(t, []string{"ls"}, h.commands())
			})
		})
	}
}

// A character may come in pieces, from the user and on its way to the line editor.
func TestConsoleCutCharacterRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, nil, nil).run()
		line := "echo é語😀"
		for i := range len(line) {
			h.typ(line[i : i+1])
		}
		h.typ("\r")
		long := []string{strings.Repeat("é", 500), "a" + strings.Repeat("é", 500), strings.Repeat("😀", 300), "ab" + strings.Repeat("語", 400)}
		for _, l := range long {
			h.typ(l + "\r")
		}
		require.Equal(t, append([]string{line}, long...), h.commands())
	})
}

// An invalid byte behind the Enter or while a line runs is dropped with the rest of that input:
// it refuses neither the line that runs nor the next one.
func TestConsoleInvalidByteDuringExecIsDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sigs []string
		h := newHarness(t, answering(map[string]targetFunc{sleepScript: sleeper(&sigs, true)}), nil).run()
		h.typ("sleep 9\r\xe9x\xc3", "\xe9", "y\xc3", "\x03")
		require.Equal(t, []string{"INT"}, sigs)
		h.typ("ls\r")
		require.Equal(t, []string{"sleep 9", "ls"}, h.commands())
	})
}

// The input ends in the middle of a character: the console ends and runs nothing.
func TestConsoleInputEndsInCharacter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, nil, nil).run()
		h.typ("rm x\xc3")
		require.NoError(t, h.kb.Close())
		require.NoError(t, h.ended())
		h.endsWith("$ rm x")
		require.Empty(t, h.commands())
	})
}
