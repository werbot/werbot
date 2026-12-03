package redisconnector

import (
	"bufio"
	"bytes"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// pieces reads b in pieces of the given sizes, in turn.
type pieces struct {
	b     []byte
	sizes []int
	i     int
}

func (p *pieces) Read(out []byte) (int, error) {
	if len(p.b) == 0 {
		return 0, nil
	}
	n := copy(out[:min(len(out), p.sizes[p.i%len(p.sizes)])], p.b)
	p.b, p.i = p.b[n:], p.i+1
	return n, nil
}

// rawTap writes to the client stream w and keeps the size of each write
// that bypassed the client writer.
type rawTap struct {
	w     *bytes.Buffer
	sizes []int
}

func (r *rawTap) Write(p []byte) (int, error) {
	r.sizes = append(r.sizes, len(p))
	return r.w.Write(p)
}

// TestRepliesRawCopy sends large bulk values from the read-ahead buffers
// straight to the client stream: the client gets every reply as sent, in
// order, small database reads still leave together, and full read-ahead
// chunks are written as they are.
func TestRepliesRawCopy(t *testing.T) {
	big := bytes.Repeat([]byte("0123456789"), 30_000) // 300 000 bytes: past bufSize
	var in bytes.Buffer
	in.WriteString("+OK\r\n$" + strconv.Itoa(len(big)) + "\r\n")
	in.Write(big)
	in.WriteString("\r\n$3\r\nabc\r\n*2\r\n$" + strconv.Itoa(len(big)) + "\r\n")
	in.Write(big)
	in.WriteString("\r\n:7\r\n")
	for _, sizes := range [][]int{{dbproxy.ReadAheadSize}, {7 << 10, dbproxy.ReadAheadSize, 3}} {
		ra := dbproxy.NewReadAhead(&pieces{b: bytes.Clone(in.Bytes()), sizes: sizes})
		t.Cleanup(func() { _ = ra.Close() })
		out := &bytes.Buffer{}
		raw := &rawTap{w: out}
		q := newQueue(bufio.NewWriterSize(out, bufSize))
		r := &replies{q: q, src: bufio.NewReaderSize(ra, bufSize), resp3: &atomic.Bool{}, ra: ra, raw: raw}
		var total int64
		for range 4 {
			n, err := r.copy(q.cw)
			require.NoError(t, err)
			total += n
		}
		require.NoError(t, q.flush())
		require.Equal(t, int64(in.Len()), total, "bytes read, sizes %v", sizes)
		require.Equal(t, in.String(), out.String(), "sizes %v", sizes)
		require.Contains(t, raw.sizes, dbproxy.ReadAheadSize, "a full chunk goes out as it is, sizes %v", sizes)
		for _, n := range raw.sizes {
			require.GreaterOrEqual(t, n, bufSize/2, "a small read leaves with others, sizes %v: %v", sizes, raw.sizes)
		}
	}
}
