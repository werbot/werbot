package console

import (
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"golang.org/x/term"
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

// A control character that is no key of the line editor never leads to a line without it: with
// other input in one read it refuses the line, and after one of its own so does an Enter that
// comes with other input. The same Enter refuses a line with an escape sequence.
func TestConsoleUnusedKeyRefusesLine(t *testing.T) {
	cases := map[string][]string{
		"key, then the rest":     {"rm a", "\t", "b\r"},
		"key, then the rest, LF": {"rm a", "\t", "b\n"},
		"key, more input":        {"rm a", "\t", "b", "c", "\x7f\r"},
		"key, two line ends":     {"rm a", "\t", "\r\r"},
		"key held down":          {"rm a", "\t\t", "b\r"},
		"key, end with a key":    {"rm a", "\t", "b\r\t"},
		"key, end in a paste":    {"rm a", "\t", "\x1b[200~\r"},
		"key in a paste":         {"\x1b[200~rm a", "\t", "b\r\x1b[201~"},
		"end of a paste":         {"\x1b[200~rm a", "\t\x1b[201~", "\r"},
		"cut marker":             {"rm a\x1b[20", "\t0~b\r"},
		"before the line":        {"\trm a\r"},
		"before the end":         {"rm a\t\r"},
		"no end yet":             {"rm a\tb"},
		"escape, one read":       {"rm a\x1b 1/xyz\r"},
		"escape, then the rest":  {"rm a", "\x1b", " 1/xyz\r"},
		"escape takes the Enter": {"\x1b", "\r", "rm x\r"},
		"escape takes a Ctrl-C":  {"\x1b", "\x03", "rm x\r"},
		"arrow and Enter":        {"rm a", "\x1b[D\r"},
		"arrow, then the rest":   {"rm a", "\x1b[D", "b\r"},
		"marker behind escape":   {"rm a\x1b\x1b[200~x\r"},
		"rest of a paste":        {"rm a\tb\rrm y\rrm z\r", "\r"},
	}
	for _, c := range unusedKeys {
		cases[fmt.Sprintf("one read %q", c)] = []string{"rm a" + string(c) + "b\r"}
	}
	for name, keys := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, nil, nil).run()
				h.typ(keys...)
				h.endsWith(refusal)
				h.typ("\x03")
				h.endsWith(refusal + "[1] alice@db:~$ ")
				h.typ("\r", "\x10\r") // nor with the next Enter, nor from the history
				require.Empty(t, h.commands())
				h.typ("ls\r")
				require.Equal(t, []string{"ls"}, h.commands())
			})
		})
	}
}

// Such a key on its own does nothing, and an escape sequence what it always did: the line runs
// with an Enter of its own. The next line, a paste and the other keys of the editor are as always.
func TestConsoleUnusedKeyAlone(t *testing.T) {
	for name, tc := range map[string]struct{ keys, want []string }{
		"CR":                {[]string{"\t", "ls", "\r"}, []string{"ls"}},
		"LF":                {[]string{"\t", "ls", "\n"}, []string{"ls"}},
		"CRLF":              {[]string{"\t", "ls", "\r\n"}, []string{"ls"}},
		"in the line":       {[]string{"rm a", "\t", "b", "\r"}, []string{"rm ab"}},
		"held down":         {[]string{"rm a", "\t\t", "b", "\r"}, []string{"rm ab"}},
		"after Ctrl-C":      {[]string{"rm a", "\t", "\x03", "ls\r"}, []string{"ls"}},
		"Ctrl-C and more":   {[]string{"rm a", "\t", "\x03ls\r", "ls -l\r"}, []string{"ls -l"}},
		"after a line":      {[]string{"ls", "\t", "\r", "ls -l\r"}, []string{"ls", "ls -l"}},
		"behind the line":   {[]string{"ls\r\tb", "ls -l\r"}, []string{"ls", "ls -l"}},
		"behind a Ctrl-C":   {[]string{"rm a\x03\tb", "ls\r"}, []string{"ls"}},
		"paste":             {[]string{"\x1b[200~ls\x1b[201~\r"}, []string{"ls"}},
		"paste, own marker": {[]string{"\x1b[200~", "ls\x1b[201~\r"}, []string{"ls"}},
		"paste, cut marker": {[]string{"\x1b", "[200~ls\x1b[2", "01~\r"}, []string{"ls"}},
		"arrows, delete":    {[]string{"l", "\x1b[D", "\x1b[C", "\x1b[3~", "\x1b[Hx\x1b[F", "s", "\r"}, []string{"xls"}},
		"behind, an arrow":  {[]string{"ls\r\x1b[A", "ls -l\r"}, []string{"ls", "ls -l"}},
		"keys, one read":    {[]string{"zz\x15yxls\x01\x04\x06\x7f\x05 bq\x08\x17-l\x02\x0b\x0c\x14\r"}, []string{"ls- "}},
		"history, one read": {[]string{"ls\r", "\x10\x0e\x10 -l\r"}, []string{"ls", "ls -l"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, nil, nil).run()
				h.typ(tc.keys...)
				require.Equal(t, tc.want, h.commands())
				require.NotContains(t, h.screen.String(), refusal)
			})
		})
	}
}

// A bare escape swallows what follows it, an Enter too. What runs then is what the screen shows.
func TestConsoleEscapeRunsWhatIsShown(t *testing.T) {
	for want, keys := range map[string][]string{
		"m x":  {"\x1b", "\r", "rm x", "\r"},
		"m y":  {"\x1b", "r", "m y", "\r"},
		"m z":  {"\x1b", "\x03", "rm z", "\r"},
		"rm b": {"rm ", "\x1b", "\t", "a", "b", "\r"},
	} {
		synctest.Test(t, func(t *testing.T) {
			h := newHarness(t, nil, nil).run()
			h.typ(keys...)
			require.Equal(t, []string{want}, h.commands())
			h.endsWith("\r\nalice@db:~$ " + want + "\r\nalice@db:~$ ")
		})
	}
}

// unusedKeys are the control characters x/term has no function for: it hands these alone to the
// callback, and leaves them out.
func TestUnusedKeysAreThoseOfTheEditor(t *testing.T) {
	var got []byte
	for c := range byte(0x80) {
		if c >= ' ' && c != 0x7f {
			continue
		}
		e := term.NewTerminal(struct {
			io.Reader
			io.Writer
		}{strings.NewReader("a" + string(c) + "\r"), io.Discard}, "")
		e.AutoCompleteCallback = func(_ string, _ int, key rune) (string, int, bool) {
			if key == rune(c) {
				got = append(got, c)
			}
			return "", 0, false
		}
		_, _ = e.ReadLine()
	}
	require.Equal(t, unusedKeys, string(got))
}

// Several reads may wait for the line editor: each counts for the line it is part of.
func TestInputUnusedKeyWaiting(t *testing.T) {
	read := func(feeds ...string) (line string, err error) {
		in := &input{}
		in.more = sync.NewCond(&in.mu)
		in.arm()
		for _, f := range feeds {
			in.feed([]byte(f))
		}
		for b := make([]byte, 16); err == nil && !strings.HasSuffix(line, "\r"); {
			var n int
			n, err = in.Read(b)
			line += string(b[:n])
		}
		require.Equal(t, err != nil, in.disarm(nil))
		return line, err
	}
	_, err := read("rm a", "\t", "b\r")
	require.ErrorIs(t, err, errLineRefused)
	line, err := read("ls\r", "\t", "x\ty\r") // behind the line
	require.NoError(t, err)
	require.Equal(t, "ls\r", line)
	_, err = read(strings.Repeat("a", maxWaiting), "a\r") // more than may wait
	require.ErrorIs(t, err, errLineRefused)
}
