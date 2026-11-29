package redisconnector

import (
	"bufio"
	"bytes"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// copyRaw copies one reply of src through a copier whose raw pair is the
// reader behind src and the buffer behind dst; it returns what the client
// gets and the bytes read.
func copyRaw(t *testing.T, src string, lim *replyLimit) (string, int64) {
	t.Helper()
	var out bytes.Buffer
	r := strings.NewReader(src)
	w := bufio.NewWriterSize(&out, bufSize)
	_, n, err := (&copier{dst: w, src: bufio.NewReaderSize(r, bufSize), lim: lim, raw: &rawPair{w: &out, r: r}}).reply()
	require.NoError(t, err)
	require.NoError(t, w.Flush())
	return out.String(), n
}

func TestCopySplicesLargeBulk(t *testing.T) {
	value := strings.Repeat("v", 3*bufSize)
	reply := "*2\r\n$" + strconv.Itoa(len(value)) + "\r\n" + value + "\r\n+OK\r\n"
	// the header goes first, the value raw, the rest buffered; a diff of
	// 192 KiB is unreadable, so only equality is checked
	out, n := copyRaw(t, reply, nil)
	assert.True(t, out == reply, "unchanged")
	assert.Equal(t, int64(len(reply)), n)

	// a masked value never takes the raw path
	out, _ = copyRaw(t, reply, &replyLimit{mask: bytes.ToUpper})
	assert.True(t, out == strings.ReplaceAll(reply, "v", "V"), "masked")

	// a value past an agent's limit is read to its end, never sent
	out, n = copyRaw(t, reply, &replyLimit{max: 1024})
	assert.Equal(t, "*2\r\n-ERR werbot: result exceeds 1024 bytes\r\n$-1\r\n", out)
	assert.Equal(t, int64(len(reply)), n)
}
