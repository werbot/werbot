package mysqlconnector

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
)

// pkt is a packet of seq with the payload parts joined.
func pkt(seq byte, parts ...[]byte) []byte {
	p := bytes.Join(parts, nil)
	n := len(p) & maxPayload
	return append([]byte{byte(n & 0xff), byte(n >> 8 & 0xff), byte(n >> 16), seq}, p...)
}

// lenStr is s as a length-encoded string.
func lenStr(s []byte) []byte { return append(mysql.PutLengthEncodedInt(uint64(len(s))), s...) }

func colDef(name string, typ byte) []byte {
	var b []byte
	for _, s := range []string{"def", "app", "t", "t", name, name} {
		b = append(b, lenStr([]byte(s))...)
	}
	return append(b, 0x0c, 33, 0, 0xff, 0, 0, 0, typ, 0, 0, 0, 0, 0)
}

func eofPacket(status uint16) []byte {
	return binary.LittleEndian.AppendUint16([]byte{0xfe, 0, 0}, status)
}

func okPacket(status uint16) []byte {
	return append(binary.LittleEndian.AppendUint16([]byte{0x00, 0, 0}, status), 0, 0)
}

func errPacket(code uint16, state, msg string) []byte {
	return append(binary.LittleEndian.AppendUint16([]byte{0xff}, code), "#"+state+msg...)
}

// textRow is a text row of cells, nil cells NULL.
func textRow(cells ...[]byte) []byte {
	var b []byte
	for _, c := range cells {
		if c == nil {
			b = append(b, 0xfb)
			continue
		}
		b = append(b, lenStr(c)...)
	}
	return b
}

func reader(b []byte) *bufio.Reader { return bufio.NewReader(bytes.NewReader(b)) }

func TestReadPacket(t *testing.T) {
	r := reader(append(pkt(0, []byte("\x03sel")), pkt(7)...))
	var buf []byte
	for _, want := range []string{"0 \x03sel <nil>", "7  <nil>", "0  EOF"} {
		seq, p, err := readPacket(r, buf)
		if got := fmt.Sprintf("%d %s %v", seq, p, err); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
		buf = p
	}
	for in, want := range map[string]error{
		"\xff\xff\xff\x00":   errPacketTooLarge, // a payload that needs more packets
		"\x05\x00":           io.ErrUnexpectedEOF,
		"\x05\x00\x00\x00ab": io.ErrUnexpectedEOF,
	} {
		if _, _, err := readPacket(reader([]byte(in)), nil); !errors.Is(err, want) {
			t.Fatalf("%q: %v", in, err)
		}
	}
}

// A length the stream does not hold allocates only what arrives.
func TestReadPacketGrowsWithInput(t *testing.T) {
	stream := append([]byte{0xfe, 0xff, 0xff, 0}, make([]byte, 100)...)
	if _, p, err := readPacket(reader(stream), nil); err != io.ErrUnexpectedEOF || cap(p) > 8192 {
		t.Fatalf("cap %d, %v", cap(p), err)
	}
}

func TestWriteErr(t *testing.T) {
	var out bytes.Buffer
	w := bufio.NewWriter(&out)
	if err := writeErr(w, 3, 1227, "42000", "x"); err != nil {
		t.Fatal(err)
	}
	_ = w.Flush()
	want := []byte{10, 0, 0, 3, 0xff, 0xcb, 0x04, 0x23, 0x34, 0x32, 0x30, 0x30, 0x30, 0x78}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("got % x", out.Bytes())
	}
}

func TestWritePacket(t *testing.T) {
	var out bytes.Buffer
	w := bufio.NewWriter(&out)
	if err := writePacket(w, 2, []byte("ab")); err != nil {
		t.Fatal(err)
	}
	if err := writePacket(w, 3, make([]byte, maxPayload)); !errors.Is(err, errPacketTooLarge) {
		t.Fatalf("maxPayload: %v", err)
	}
	_ = w.Flush()
	if !bytes.Equal(out.Bytes(), pkt(2, []byte("ab"))) {
		t.Fatalf("got % x", out.Bytes())
	}
}

func TestLenenc(t *testing.T) {
	for _, c := range []struct {
		b  []byte
		v  uint64
		w  int
		ok bool
	}{
		{nil, 0, 0, false},
		{[]byte{0xfb}, 0, 0, false}, // NULL
		{[]byte{0xff, 1, 2}, 0, 0, false},
		{[]byte{250, 9}, 250, 1, true},
		{[]byte{0xfc, 0x01, 0x02}, 0x0201, 3, true},
		{[]byte{0xfc, 0x01}, 0, 0, false},
		{[]byte{0xfd, 1, 2, 3}, 0x030201, 4, true},
		{[]byte{0xfe, 1, 0, 0, 0, 0, 0, 0, 1}, 1<<56 | 1, 9, true},
		{[]byte{0xfe, 1, 0, 0, 0, 0, 0, 0}, 0, 0, false},
	} {
		if v, w, ok := lenenc(c.b); ok != c.ok || ok && (v != c.v || w != c.w) {
			t.Errorf("lenenc(%x) = %d, %d, %v", c.b, v, w, ok)
		}
	}
}
