package console

import (
	"context"
	"io"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// sleeper is a line that runs until its channel closes, reporting the signals it gets.
func sleeper(sigs *[]string, exitOnInt bool) targetFunc {
	return func(ctx context.Context, _ string, _ io.Writer, sig <-chan string) (int, error) {
		for {
			select {
			case s := <-sig:
				*sigs = append(*sigs, s)
				if exitOnInt {
					return 130, nil
				}
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
	}
}

const sleepScript = "cd -- '/home/u' || exit 1\nsleep 9"

func TestConsoleCtrlCAtPrompt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, nil, nil).run()
		h.typ("ls\r", "ab\x03")
		h.endsWith("alice@db:~$ ab^C\r\nalice@db:~$ ")
		h.running()
		h.typ("\x1b[A", "\r") // the previous line from the history
		require.Equal(t, []string{"ls", "ls"}, h.commands())
	})
}

func TestConsoleCtrlCDuringExec(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sigs []string
		h := newHarness(t, answering(map[string]targetFunc{sleepScript: sleeper(&sigs, true)}), nil).run()
		h.typ("sleep 9\rabc\r", "xyz\r")
		h.running()
		h.typ("\x03")
		require.Equal(t, []string{"INT"}, sigs)
		h.endsWith("sleep 9\r\n[130] alice@db:~$ ")
		h.typ("\r")
		require.Equal(t, []string{"sleep 9"}, h.commands(), "input typed during the line is dropped")
	})
}

// Ruling R4: a second Ctrl-C during the same line closes its channel.
func TestConsoleSecondCtrlCCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sigs []string
		h := newHarness(t, answering(map[string]targetFunc{sleepScript: sleeper(&sigs, false)}), nil).run()
		h.typ("sleep 9\r", "\x03")
		require.Equal(t, []string{"INT"}, sigs)
		h.endsWith("sleep 9\r\n")
		h.typ("\x03")
		h.endsWith("sleep 9\r\n^C\r\n[130] alice@db:~$ ")
		h.running()
	})
}

func TestConsoleCtrlCDuringApproval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, nil, func(ctx context.Context, _ string) (gateway.CommandCheck, error) {
			<-ctx.Done()
			return gateway.CommandCheck{}, ctx.Err()
		}).run()
		h.typ("rm x\r", "\x03")
		h.endsWith("rm x\r\n^C\r\n[130] alice@db:~$ ")
		_, execs, _ := h.calls()
		require.Equal(t, []string{startCommand}, execs)
	})
}

const refusal = "\r\nCommand denied: line is too long, not UTF-8 or has control characters\r\nInput is dropped, press Ctrl-C for a new prompt\r\n"

// Ruling G28: a line with a control character or over 4096 bytes runs nothing.
func TestConsoleRefusesControlCharacters(t *testing.T) {
	for name, line := range map[string]string{
		"C1 control": "ls\u0085x",
		"too long":   strings.Repeat("é", 2100),
		"editor cap": strings.Repeat("a", 5000), // term keeps 4096 runes of it
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, nil, nil).run()
				h.typ(line + "\r")
				h.endsWith(refusal)
				require.Empty(t, h.commands())
				h.typ("\x03")
				h.endsWith(refusal + "[1] alice@db:~$ ")
				h.typ("ls\r")
				require.Equal(t, []string{"ls"}, h.commands())
			})
		})
	}
}

// Ruling G28: bracketed-paste markers, also split across reads, never reach the line editor.
func TestConsolePasteMarkersStripped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, nil, nil).run()
		h.typ("\x1b[20", "0~ls", " -l\x1b[2", "01~\r")
		h.typ("\x1b[200~\x1b[200~pwd -P\x1b[201~\r")
		require.Equal(t, []string{"ls -l", "pwd -P"}, h.commands())
	})
}

// Ruling G29: an escape sequence that fills the line editor's buffer ends the console.
func TestConsoleEscapeOverflow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, nil, nil).run()
		h.typ("\x1b[" + strings.Repeat("1", 300))
		require.NoError(t, h.ended())
		h.endsWith("Console input error\r\n")
		require.Empty(t, h.commands())
	})
}

// A line over the limit never runs shortened, whatever key follows it, and the rest of its
// input never runs either, line ends included: only a Ctrl-C of its own brings a new prompt.
func TestConsoleLongLineNeverRunsCut(t *testing.T) {
	long := "echo " + strings.Repeat("a", maxLineBytes-20)
	for name, keys := range map[string]string{
		"backspace":        "\x7f",
		"backspaces":       strings.Repeat("\x7f", 100),
		"word":             "\x17",
		"whole line":       "\x15ls",
		"insert at start":  "\x01ls ",
		"insert in middle": strings.Repeat("\x1b[D", 50) + "b",
		"end of line":      "\x02\x02\x0b",
		"transpose":        "\x14\x7f",
		"other history":    "\x10",
		"line end":         "",
	} {
		for _, whole := range []bool{true, false} {
			t.Run(name+"/"+strconv.FormatBool(whole), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := newHarness(t, nil, nil).run()
					h.typ("ls\r", long+"\r", "\x10") // the last one from the history again
					ran := []string{"ls", long}
					require.Equal(t, ran, h.commands())
					rest := strings.Repeat("b", 30) + keys + "\rrm a\rrm b\x03\rrm c\r"
					if whole {
						h.typ(rest)
					} else {
						for i := range len(rest) - len("\x03\rrm c\r") {
							h.typ(rest[i : i+1])
						}
					}
					time.Sleep(time.Hour) // however slow the rest is
					h.typ("rm d\x03rm e\r", "\r")
					require.Equal(t, ran, h.commands())
					h.endsWith(refusal)
					h.typ("\x03", "pwd -P\r")
					ran = append(ran, "pwd -P")
					require.Equal(t, ran, h.commands())

					h.typ("\x10\x10"+rest, "\r") // refused once more
					h.endsWith(refusal)
					h.typ("rm f\r")
					require.Equal(t, ran, h.commands())
					require.NoError(t, h.kb.Close())
					require.NoError(t, h.ended())
				})
			})
		}
	}
}

// A line at the limit is not refused before its end, and editing it is.
func TestConsoleLineAtLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, nil, nil).run()
		at := strings.Repeat("a", maxLineBytes-1)
		h.typ(at + "\r")
		require.Equal(t, []string{at}, h.commands())
		h.typ("\x10\x7f\x7fbb\r")
		require.Equal(t, []string{at, at[2:] + "bb"}, h.commands())
	})
}

// What waits for the line editor is bounded. Once it was too much the line is refused, also
// when a Ctrl-C or more of the line comes before the editor reads again.
func TestInputWaitingIsBounded(t *testing.T) {
	src, kb := io.Pipe()
	defer kb.Close() //nolint:errcheck // test keyboard
	in := newInput(src, gateway.NewLiveSink(nil))
	in.arm()
	in.feed([]byte("ls"))
	b := make([]byte, 16)
	n, err := in.Read(b)
	require.NoError(t, err)
	require.Equal(t, "ls", string(b[:n]))
	for range 64 {
		in.feed(make([]byte, 32<<10))
		require.LessOrEqual(t, len(in.buf), maxWaiting)
	}
	in.feed([]byte("\x03"))
	in.feed([]byte(" /srv\r"))
	_, err = in.Read(b)
	require.ErrorIs(t, err, errLineRefused)
}
