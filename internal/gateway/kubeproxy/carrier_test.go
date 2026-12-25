package kubeproxy

import (
	"encoding/binary"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// message is a frame of a WebSocket, masked as those of a client are.
func message(opcode byte, masked bool, payload []byte) []byte {
	out, mask := []byte{0x80 | opcode}, byte(0)
	if masked {
		mask = 0x80
	}
	switch n := len(payload); {
	case n < 126:
		out = append(out, mask|byte(n))
	case n < 1<<16:
		out = binary.BigEndian.AppendUint16(append(out, mask|126), uint16(n))
	default:
		out = binary.BigEndian.AppendUint64(append(out, mask|127), uint64(n))
	}
	if !masked {
		return append(out, payload...)
	}
	key := [4]byte{0x91, 0x02, 0xa3, 0x44}
	out = append(out, key[:]...)
	for i, b := range payload {
		out = append(out, b^key[i%4])
	}
	return out
}

// spdyFrame is a control frame of kind, or a data frame when it is 0.
func spdyFrame(kind uint16, size int) []byte {
	out := []byte{0, 0, 0, 1, 0, 0, 0, 0}
	if kind > 0 {
		binary.BigEndian.PutUint16(out, 0x8003)
		binary.BigEndian.PutUint16(out[2:], kind)
	}
	binary.BigEndian.PutUint32(out[4:], uint32(size)) //nolint:gosec // of this test
	return append(out, make([]byte, size)...)
}

// Whatever the pieces it is read in, a stream of pings carries nothing, and each
// other frame among them does.
func TestCarrier(t *testing.T) {
	ping, data, empty, open := spdyFrame(spdyPing, 4), spdyFrame(0, 70<<10), spdyFrame(0, 0), spdyFrame(spdySynStream, 200)
	plain, tunnel := carrier{spdy: true}, carrier{webSocket: true, spdy: true}
	type part struct {
		b    []byte
		some bool
	}
	for name, tc := range map[string]struct {
		c     carrier
		parts []part
	}{
		"SPDY": {plain, []part{{ping, false}, {data[:100], true}, {data[100:], true}, {ping[:9], false}, {ping[9:], false}, {empty, true}, {ping, false}, {open, true}, {ping, false}}},
		"in messages": {tunnel, []part{
			{message(2, true, ping), false}, {message(2, true, data), true}, {message(9, true, []byte("beat")), false},
			{message(2, false, ping[:5]), false}, {message(10, false, nil), false}, {message(0, true, ping[5:]), false},
			{message(2, true, append(spdyFrame(spdyPing, 5), ping...)), false}, {message(2, true, ping), false},
			{message(2, true, empty), true}, {message(2, true, ping), false}, {message(2, true, append(slices.Clone(ping), open...)), true}, {message(8, false, []byte{3, 232}), false},
		}},
		"other messages": {carrier{webSocket: true}, []part{{message(9, true, []byte("x")), false}, {message(2, true, []byte("x")), true}, {message(2, true, nil), false}, {message(1, false, ping), true}}},
		"other bytes":    {carrier{}, []part{{ping, true}, {nil, false}}},
	} {
		t.Run(name, func(t *testing.T) {
			whole, bytewise, pieces := tc.c, tc.c, tc.c
			for i, p := range tc.parts {
				require.Equal(t, p.some, whole.carries(p.b), "part %d", i)
				some := false
				for j := range p.b {
					some = bytewise.carries(p.b[j:j+1]) || some
				}
				require.Equal(t, p.some, some, "part %d by bytes", i)
				some = false
				for rest := p.b; len(rest) > 0; {
					k := 1 + rand.IntN(len(rest)) //nolint:gosec // of this test
					some, rest = pieces.carries(rest[:k]) || some, rest[k:]
				}
				require.Equal(t, p.some, some, "part %d in pieces", i)
			}
		})
	}
}
