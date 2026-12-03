package redisconnector

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	connredis "github.com/werbot/werbot/internal/connector/redis"
)

// copyString copies one reply of src through copyReply and returns what
// the client gets, the push flag, the bytes read and the error.
func copyString(src string, lim *replyLimit) (string, bool, int64, error) {
	var out bytes.Buffer
	w := bufio.NewWriter(&out)
	push, n, err := copyReply(w, bufio.NewReader(strings.NewReader(src)), lim)
	_ = w.Flush()
	return out.String(), push, n, err
}

// wellFormed requires src to be exactly one complete reply.
func wellFormed(t *testing.T, src string) {
	t.Helper()
	_, _, n, err := copyString(src, nil)
	require.NoError(t, err, "%q", src)
	assert.Equal(t, int64(len(src)), n)
}

// passThrough copies src and requires it to arrive unchanged.
func passThrough(t *testing.T, src string, wantPush bool) {
	t.Helper()
	out, push, n, err := copyString(src, nil)
	require.NoError(t, err, "%q", src)
	assert.Equal(t, src, out)
	assert.Equal(t, int64(len(src)), n)
	assert.Equal(t, wantPush, push, "%q", src)
}

func TestCopyReplyRESP2(t *testing.T) {
	for _, src := range []string{
		"+OK\r\n", "-ERR unknown command\r\n", ":42\r\n", ":-1\r\n", "$5\r\nhello\r\n", "$0\r\n\r\n", "$-1\r\n",
		"*-1\r\n", "*0\r\n", "$3\r\na\r\n\r\n",
		"*3\r\n$3\r\nfoo\r\n:1\r\n*2\r\n+a\r\n$-1\r\n",
	} {
		passThrough(t, src, false)
	}
}

func TestCopyReplyRESP3(t *testing.T) {
	for _, src := range []string{
		"%2\r\n+a\r\n:1\r\n+b\r\n*1\r\n,1.5\r\n", "~2\r\n+x\r\n+y\r\n", ",3.14\r\n", ",inf\r\n", "#t\r\n", "#f\r\n",
		"(3492890328409238509324850943850943825024385\r\n", "=15\r\ntxt:Some string\r\n", "_\r\n", "!9\r\nERR boom!\r\n",
		"*2\r\n|1\r\n+ttl\r\n:3\r\n$1\r\nv\r\n:2\r\n",
	} {
		passThrough(t, src, false)
	}
	passThrough(t, ">3\r\n$7\r\nmessage\r\n$2\r\nch\r\n$1\r\nx\r\n", true)
	passThrough(t, "|1\r\n+key-popularity\r\n%1\r\n$1\r\na\r\n,0.19\r\n>2\r\n+a\r\n+b\r\n", true)

	src := "|1\r\n$1\r\nk\r\n$1\r\nv\r\n+OK\r\n"
	r := bufio.NewReader(strings.NewReader(src + ":7\r\n"))
	var out bytes.Buffer
	w := bufio.NewWriter(&out)
	push, n, err := copyReply(w, r, nil)
	require.NoError(t, err)
	require.NoError(t, w.Flush())
	assert.Equal(t, src, out.String(), "the attribute travels with its reply")
	assert.Equal(t, int64(len(src)), n)
	assert.False(t, push)
	next, _ := r.ReadString('\n')
	assert.Equal(t, ":7\r\n", next, "one reply read, the next one left")
}

func TestCopyReplyStreamedRejected(t *testing.T) {
	for _, src := range []string{"$?\r\n;4\r\nHell\r\n;0\r\n", "*?\r\n:1\r\n.\r\n", "%?\r\n", "~?\r\n", ">?\r\n", "|?\r\n", "=?\r\n", "!?\r\n"} {
		_, _, _, err := copyString(src, nil)
		assert.ErrorIs(t, err, errStreamedRESP3, "%q", src)
	}
}

func TestCopyReplyDepthLimit(t *testing.T) {
	nested := func(d int) string { return strings.Repeat("*1\r\n", d) + ":1\r\n" }
	passThrough(t, nested(connredis.MaxDepth), false)
	_, _, _, err := copyString(nested(connredis.MaxDepth+1), nil)
	assert.ErrorIs(t, err, connredis.ErrDepth)
	_, _, _, err = copyString(strings.Repeat("%1\r\n", connredis.MaxDepth+1)+":1\r\n:1\r\n", nil)
	assert.ErrorIs(t, err, connredis.ErrDepth, "maps nest as arrays do")
	_, _, _, err = copyString(strings.Repeat("|1\r\n", connredis.MaxDepth+1)+":1\r\n:1\r\n", nil)
	assert.ErrorIs(t, err, connredis.ErrDepth, "and so do attributes")
}

func TestCopyReplyLineLimit(t *testing.T) {
	long := "+" + strings.Repeat("a", connredis.MaxLine-1)
	passThrough(t, long+"\r\n", false)
	_, _, _, err := copyString(long+"a", nil)
	assert.ErrorIs(t, err, connredis.ErrLine, "a line of 64 KiB + 1 without CRLF")
	_, _, _, err = copyString(long+"a\r\n", nil)
	assert.ErrorIs(t, err, connredis.ErrLine)
	_, _, _, err = copyString("!70000\r\n"+strings.Repeat("e", 70000)+"\r\n", nil)
	assert.ErrorIs(t, err, connredis.ErrLine, "a blob error is read whole: it is bounded as a line")
}

func TestCopyReplyMalformed(t *testing.T) {
	for _, src := range []string{
		"\r\n", "?x\r\n", "+OK\n", "$+1\r\na\r\n", "$-2\r\n", "$1\r\nab\r\n", "$1\r\na", "*1\r\n", "*x\r\n",
		"%-1\r\n", "~-1\r\n", "=-1\r\n", "$01\r\na\r\n", "!09\r\n000000000\r\n", "*-0\r\n", "$-01\r\n", "$536870913\r\n", "*1\r\n?\r\n",
	} {
		_, _, _, err := copyString(src, nil)
		assert.Error(t, err, "%q", src)
	}
	_, _, n, err := copyString("", nil)
	assert.ErrorIs(t, err, io.EOF, "no reply started")
	assert.Zero(t, n)
	_, _, _, err = copyString("*2\r\n:1\r\n", nil)
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF, "a reply cut short")
}

func TestCopyReplyLimit(t *testing.T) {
	big := "$20\r\n" + strings.Repeat("v", 20) + "\r\n"
	r := bufio.NewReader(strings.NewReader(big + "+next\r\n"))
	var out bytes.Buffer
	w := bufio.NewWriter(&out)
	_, n, err := copyReply(w, r, &replyLimit{max: 10})
	require.NoError(t, err)
	require.NoError(t, w.Flush())
	assert.Equal(t, "-ERR werbot: result exceeds 10 bytes\r\n", out.String())
	assert.Equal(t, int64(len(big)), n, "the value is read from the database")
	rest, _ := r.ReadString('\n')
	assert.Equal(t, "+next\r\n", rest)

	// Every byte counts: the header (4) and the first value (12) fit 20, the second passes it.
	arr := "*3\r\n" + strings.Repeat("$6\r\nfoobar\r\n", 3)
	got, _, _, err := copyString(arr, &replyLimit{max: 20})
	require.NoError(t, err)
	assert.Equal(t, "*3\r\n$6\r\nfoobar\r\n-ERR werbot: result exceeds 20 bytes\r\n$-1\r\n", got)
	got, _, _, err = copyString(arr, &replyLimit{max: 20, resp3: true})
	require.NoError(t, err)
	assert.Equal(t, "*3\r\n$6\r\nfoobar\r\n-ERR werbot: result exceeds 20 bytes\r\n_\r\n", got)

	lim := &replyLimit{max: 20}
	for range 3 {
		got, _, _, err = copyString("$6\r\nfoobar\r\n", lim)
		require.NoError(t, err)
		assert.Equal(t, "$6\r\nfoobar\r\n", got, "the count starts again with each reply")
	}
}

// Integers, simple strings and doubles count as bulk values do (G8): past
// the limit the element over it is the error and every later element a
// null of its kind, with the counts kept.
func TestCopyReplyLimitCountsEveryByte(t *testing.T) {
	for _, tc := range []struct {
		name, elem string
		resp3      bool
	}{
		{"integers", ":12345\r\n", false}, {"simple strings", "+abcde\r\n", false},
		{"doubles", ",1.2345\r\n", true}, {"booleans", "#t\r\n", true},
	} {
		src := "*2000\r\n" + strings.Repeat(tc.elem, 2000)
		got, _, n, err := copyString(src, &replyLimit{max: 1024, resp3: tc.resp3})
		require.NoError(t, err, tc.name)
		assert.Equal(t, int64(len(src)), n, tc.name)
		fit := (1024 - len("*2000\r\n")) / len(tc.elem)
		null := "$-1\r\n"
		if tc.resp3 {
			null = "_\r\n"
		}
		want := "*2000\r\n" + strings.Repeat(tc.elem, fit) + "-ERR werbot: result exceeds 1024 bytes\r\n" + strings.Repeat(null, 2000-fit-1)
		assert.Equal(t, want, got, tc.name)
		wellFormed(t, got)
	}

	nested := "*3\r\n*2\r\n:1\r\n:2\r\n*2\r\n:3\r\n:4\r\n*2\r\n:5\r\n:6\r\n"
	got, _, _, err := copyString(nested, &replyLimit{max: 16})
	require.NoError(t, err)
	assert.Equal(t, "*3\r\n*2\r\n:1\r\n:2\r\n-ERR werbot: result exceeds 16 bytes\r\n*-1\r\n", got, "later aggregates are one null each")

	m := "%2\r\n+a\r\n:1\r\n+b\r\n:2\r\n"
	got, _, _, err = copyString(m, &replyLimit{max: 8, resp3: true})
	require.NoError(t, err)
	assert.Equal(t, "%2\r\n+a\r\n-ERR werbot: result exceeds 8 bytes\r\n_\r\n_\r\n", got, "map pairs kept")

	attr := "|1\r\n+k\r\n+v\r\n+OK\r\n"
	got, _, _, err = copyString(attr, &replyLimit{max: 6, resp3: true})
	require.NoError(t, err)
	assert.Equal(t, "|1\r\n-ERR werbot: result exceeds 6 bytes\r\n_\r\n_\r\n", got, "inside an attribute")
	got, _, _, err = copyString(attr, &replyLimit{max: 3, resp3: true})
	require.NoError(t, err)
	assert.Equal(t, "-ERR werbot: result exceeds 3 bytes\r\n", got, "an attribute over the limit is dropped, its reply is the error")
	for lim, want := range map[int64]string{
		3: ">1\r\n-ERR werbot: result exceeds 3 bytes\r\n",
		6: "|1\r\n-ERR werbot: result exceeds 6 bytes\r\n_\r\n>1\r\n_\r\n",
	} {
		got, push, _, err := copyString("|1\r\n+abc\r\n+v\r\n>2\r\n+a\r\n+b\r\n", &replyLimit{max: lim, resp3: true})
		require.NoError(t, err)
		assert.True(t, push)
		assert.Equal(t, want, got, "a top-level push the limit replaces stays a push frame: it answers no command")
		wellFormed(t, got)
	}
	got, push, _, err := copyString(">2\r\n+a\r\n+bcdef\r\n", &replyLimit{max: 10, resp3: true})
	require.NoError(t, err)
	assert.True(t, push)
	assert.Equal(t, ">2\r\n+a\r\n-ERR werbot: result exceeds 10 bytes\r\n", got, "inside a push frame elements are replaced")
	got, _, _, err = copyString("*2\r\n:1\r\n|1\r\n+k\r\n+v\r\n:2\r\n", &replyLimit{max: 10, resp3: true})
	require.NoError(t, err)
	assert.Equal(t, "*2\r\n:1\r\n-ERR werbot: result exceeds 10 bytes\r\n", got, "the element after a dropped attribute takes its place")
}

// A declared count or length allocates nothing: only the bytes that
// arrive are read, a masked value grows with them.
func TestCopyReplyNoAllocByCount(t *testing.T) {
	mask := func(p []byte) []byte { return p }
	for _, tc := range []struct {
		src string
		lim *replyLimit
	}{
		{"*2147483647\r\n:1\r\n:2\r\n:3\r\n", nil}, {"%999999999999999999\r\n:1\r\n", nil},
		{"$536870912\r\nabc", nil}, {"$536870912\r\nabc", &replyLimit{max: 1 << 30, mask: mask}},
		{"*2147483647\r\n:1\r\n", &replyLimit{max: 1 << 30, mask: mask}},
	} {
		var err error
		n := allocated(func() { _, _, _, err = copyString(tc.src, tc.lim) })
		assert.ErrorIs(t, err, io.ErrUnexpectedEOF, "%q", tc.src)
		assert.Less(t, n, uint64(1<<20), "%q", tc.src)
	}
}

// allocated is the heap bytes run allocates.
func allocated(run func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	run()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func BenchmarkCopyReply(b *testing.B) {
	value := strings.Repeat("v", 100)
	bulk := "$100\r\n" + value + "\r\n"
	for _, bc := range []struct{ name, src string }{
		{"bulk100", bulk},
		{"array100x100", "*100\r\n" + strings.Repeat(bulk, 100)},
	} {
		b.Run(bc.name, func(b *testing.B) {
			src := strings.NewReader(bc.src)
			r := bufio.NewReader(src)
			w := bufio.NewWriter(io.Discard)
			lim := &replyLimit{max: 1 << 20}
			b.SetBytes(int64(len(bc.src)))
			b.ReportAllocs()
			for b.Loop() {
				src.Reset(bc.src)
				r.Reset(src)
				if _, _, err := copyReply(w, r, lim); err != nil && !errors.Is(err, io.EOF) {
					b.Fatal(err)
				}
			}
		})
	}
}
