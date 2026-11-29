package redisconnector

import (
	"bufio"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readAll reads every command of src; err is the error that ended it.
func readAll(src string) ([][]string, error) {
	rd := newReader(bufio.NewReaderSize(strings.NewReader(src), bufSize))
	var out [][]string
	for {
		args, err := rd.next()
		if err != nil {
			return out, err
		}
		cmd := make([]string, len(args))
		for i, a := range args {
			cmd[i] = string(a)
		}
		out = append(out, cmd)
	}
}

func TestReaderCommands(t *testing.T) {
	for _, tc := range []struct {
		src  string
		want [][]string
	}{
		{"*2\r\n$3\r\nGET\r\n$1\r\nk\r\n", [][]string{{"GET", "k"}}},
		{"*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$0\r\n\r\n", [][]string{{"SET", "k", ""}}},
		{"*1\r\n$4\r\nPING\r\n*1\r\n$4\r\nPING\r\n", [][]string{{"PING"}, {"PING"}}},
		{"*0\r\n*-1\r\n*1\r\n$4\r\nPING\r\n", [][]string{{"PING"}}},            // empty arrays are no commands
		{"GET \"a b\"\r\n\r\nPING\n", [][]string{{"GET", "a b"}, {"PING"}}},    // inline, an empty line, LF only
		{"*2\r\n$3\r\nSET\r\n$4\r\na\r\nb\r\n", [][]string{{"SET", "a\r\nb"}}}, // CRLF inside a bulk
	} {
		got, err := readAll(tc.src)
		require.ErrorIs(t, err, io.EOF, "%q", tc.src)
		assert.Equal(t, tc.want, got, "%q", tc.src)
	}
}

// TestReaderRefusesNonCanonical: lengths Redis refuses (a sign, a leading
// zero, a negative bulk), a non-bulk element, a missing CRLF and unbalanced
// inline quotes are protocol errors, never a guess at the args (Ruling G4).
func TestReaderRefusesNonCanonical(t *testing.T) {
	for _, src := range []string{
		"*+1\r\n$4\r\nPING\r\n", "*01\r\n$4\r\nPING\r\n", "*1\r\n$04\r\nPING\r\n", "*1\r\n$+4\r\nPING\r\n",
		"*1\r\n$-1\r\n", "*1\r\n:1\r\n", "*1\r\n$4\r\nPINGxx", "*1\n$4\r\nPING\r\n", "*x\r\n", "*1\r\n\r\n",
		"GET \"a\r\n", "*-2\r\n",
	} {
		got, err := readAll(src)
		assert.Empty(t, got, "%q", src)
		_, ok := err.(protocolError)
		assert.True(t, ok, "%q: %v", src, err)
	}
}

// TestReaderBounds: hostile counts and lengths end the read at once
// without allocating by what they declare (Ruling T7-a): a count past
// 1048576, signed or of 19 digits, a bulk length near the int maximum,
// a command over 48 MiB in all, an inline line over 64 KiB.
func TestReaderBounds(t *testing.T) {
	for _, tc := range []struct {
		src  string
		want error
	}{
		{"*1000000000000000000\r\n", protocolError("invalid multibulk length")},
		{"*+100000000000\r\n", protocolError("invalid multibulk length")},
		{"*1048577\r\n", protocolError("invalid multibulk length")},
		{"*1\r\n$9223372036854775807\r\n", protocolError("invalid bulk length")},
		{"*1\r\n$50331649\r\n", errTooLarge},
		{"*2\r\n$3\r\nSET\r\n$50331638\r\n", errTooLarge},
		{strings.Repeat("a", bufSize+1), protocolError("too big inline request")},
		{"*1048576\r\n", io.ErrUnexpectedEOF},
		{"*1048576\r\n$1\r\na\r\n$1\r\nb\r\n", io.ErrUnexpectedEOF},
		{"*1\r\n$536870911\r\nabc", errTooLarge},
		{"*1\r\n$40000000\r\nabc", io.ErrUnexpectedEOF},
	} {
		var err error
		n := allocated(func() { _, err = readAll(tc.src) })
		assert.Equal(t, tc.want, err, "%.40q", tc.src)
		assert.Less(t, n, uint64(1<<20), "%.40q allocates by what it declares", tc.src)
	}
}

// TestReaderRequestBoundCountsHeaders: the 48 MiB bound counts every
// byte of the command, header lines included.
func TestReaderRequestBoundCountsHeaders(t *testing.T) {
	var b strings.Builder
	b.WriteString("*1048576\r\n")
	for range 1 << 20 {
		b.WriteString("$42\r\n" + strings.Repeat("x", 42) + "\r\n")
	}
	_, err := readAll(b.String())
	require.Equal(t, errTooLarge, err, "1048576 × 49 bytes pass 48 MiB")
}

func TestReaderReusesBuffers(t *testing.T) {
	rd := newReader(bufio.NewReaderSize(strings.NewReader(strings.Repeat("*2\r\n$3\r\nGET\r\n$3\r\nkey\r\n", 200)), bufSize))
	_, err := rd.next()
	require.NoError(t, err)
	allocs := testing.AllocsPerRun(100, func() {
		if _, err := rd.next(); err != nil {
			t.Fatal(err)
		}
	})
	assert.Zero(t, allocs, "a command of the usual size reuses the reader's buffers")
}

// TestRedisInlineCreditBounded: inline commands earn no credit against
// the request bound (Ruling G3): after 10 000 of them, a command over
// 48 MiB still ends the read at its header, with no growth past it.
func TestRedisInlineCreditBounded(t *testing.T) {
	src := strings.Repeat("PING\r\n", 10000) + "*2\r\n$3\r\nSET\r\n$50331649\r\n"
	var got [][]string
	var err error
	n := allocated(func() { got, err = readAll(src) })
	require.Equal(t, errTooLarge, err)
	assert.Len(t, got, 10000)
	assert.Less(t, n, uint64(4<<20), "the reader allocates by what arrived")
}

// TestReaderShrinksAfterHugeCommand: a command of many arguments leaves no
// large buffer behind for the rest of the session (R2).
func TestReaderShrinksAfterHugeCommand(t *testing.T) {
	src := "*100000\r\n" + strings.Repeat("$1\r\na\r\n", 100000) + "*1\r\n$4\r\nPING\r\n"
	rd := newReader(bufio.NewReaderSize(strings.NewReader(src), bufSize))
	args, err := rd.next()
	require.NoError(t, err)
	require.Len(t, args, 100000)
	_, err = rd.next()
	require.NoError(t, err)
	assert.LessOrEqual(t, cap(rd.ends), keepArgs)
	assert.LessOrEqual(t, cap(rd.args), keepArgs)
}
