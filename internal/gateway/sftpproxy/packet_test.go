package sftpproxy

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

// cat joins encoded fields into one packet body.
func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func u32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
func u64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }
func str(s string) []byte { return appendString(nil, s) }

// encode is the wire form of p, as a peer writes it.
func encode(t testing.TB, p packet) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := writePacket(&b, p); err != nil {
		t.Fatalf("writePacket(type %d) = %v", p.typ, err)
	}
	return b.Bytes()
}

func TestReadPacketLimits(t *testing.T) {
	limit := cat(u32(MaxPacket), []byte{typeData}, u32(1), make([]byte, MaxPacket-5))
	p, buf, err := readPacket(bytes.NewReader(limit), nil)
	if err != nil || p.typ != typeData || p.id != 1 || len(p.body) != MaxPacket-5 {
		t.Fatalf("MaxPacket: type %d id %d body %d, %v; want DATA 1 with %d bytes", p.typ, p.id, len(p.body), err, MaxPacket-5)
	}
	if cap(buf) > 4+MaxPacket {
		t.Fatalf("buffer cap %d over %d", cap(buf), 4+MaxPacket)
	}

	over := bytes.NewReader(cat(u32(MaxPacket+1), make([]byte, 64)))
	if _, _, err := readPacket(over, nil); !errors.Is(err, ErrPacketTooLarge) {
		t.Fatalf("MaxPacket+1 = %v, want ErrPacketTooLarge", err)
	}
	if over.Len() != 64 {
		t.Fatalf("MaxPacket+1 read %d body bytes, want none", 64-over.Len())
	}

	cases := []struct {
		name string
		in   []byte
		want error
	}{
		{"empty stream", nil, io.EOF},
		{"length 0", u32(0), ErrMalformed},
		{"no id", cat(u32(4), []byte{typeStat, 0, 0, 0}), ErrMalformed},
		{"header cut", []byte{0, 0}, io.ErrUnexpectedEOF},
		{"body cut", cat(u32(10), []byte{typeStat, 0, 0, 0, 1}), io.ErrUnexpectedEOF},
	}
	for _, c := range cases {
		if _, _, err := readPacket(bytes.NewReader(c.in), nil); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
}

// A length the stream does not hold allocates nothing up front.
func TestReadPacketGrowsWithStream(t *testing.T) {
	_, buf, err := readPacket(bytes.NewReader(cat(u32(MaxPacket), []byte{typeData})), nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("cut packet = %v, want io.ErrUnexpectedEOF", err)
	}
	if cap(buf) > 8192 {
		t.Fatalf("a %d byte stream grew the buffer to %d", 5+4, cap(buf))
	}
}

func TestReadPacketReusesBuffer(t *testing.T) {
	var wire bytes.Buffer
	for i := range 1000 {
		size := []int{0, 100, 32 << 10, MaxPacket - 9}[i%4]
		wire.Write(encode(t, packet{typ: typeData, id: uint32(i), body: make([]byte, size)}))
	}
	var buf []byte
	for i := range 1000 {
		p, frame, err := readPacket(&wire, buf)
		if err != nil || p.id != uint32(i) {
			t.Fatalf("packet %d: id %d, %v", i, p.id, err)
		}
		if cap(frame) > 4+MaxPacket {
			t.Fatalf("packet %d: buffer cap %d over %d", i, cap(frame), 4+MaxPacket)
		}
		buf = frame
	}
}

func TestWritePacket(t *testing.T) {
	if err := writePacket(io.Discard, packet{typ: typeData, body: make([]byte, MaxPacket-4)}); !errors.Is(err, ErrPacketTooLarge) {
		t.Fatalf("oversize write = %v, want ErrPacketTooLarge", err)
	}
	if got, want := encode(t, packet{typ: typeInit, body: u32(3)}), cat(u32(5), []byte{typeInit}, u32(3)); !bytes.Equal(got, want) {
		t.Fatalf("INIT = %x, want %x (no id)", got, want)
	}
	p, _, err := readPacket(bytes.NewReader(encode(t, packet{typ: typeVersion, body: u32(3)})), nil)
	if err != nil || p.typ != typeVersion || p.id != 0 || !bytes.Equal(p.body, u32(3)) {
		t.Fatalf("VERSION round trip = %+v, %v", p, err)
	}
	// The target's VERSION as it arrives on the wire: no id, version 3.
	v, _, err := readPacket(bytes.NewReader(cat(u32(5), []byte{typeVersion}, u32(3))), nil)
	if err != nil || checkVersion(v) != nil {
		t.Fatalf("wire VERSION 3 = %+v, %v, check %v; want accepted", v, err, checkVersion(v))
	}
}

func TestSetID(t *testing.T) {
	body := cat(str("/home/a/f"), u32(0x1a), u32(0))
	raw := encode(t, packet{typ: typeOpen, id: 7, body: body})
	setID(raw, 42)
	p, _, err := readPacket(bytes.NewReader(raw), nil)
	if err != nil || p.typ != typeOpen || p.id != 42 || !bytes.Equal(p.body, body) {
		t.Fatalf("after setID: %+v, %v; want OPEN 42 with the same body", p, err)
	}
}

func TestCheckVersion(t *testing.T) {
	exts := cat(str("posix-rename@openssh.com"), str("1"), str("copy-data"), str("1"))
	cases := []struct {
		name string
		p    packet
		want string
	}{
		{"version 3", packet{typ: typeVersion, body: cat(u32(3), exts)}, ""},
		{"version 4", packet{typ: typeVersion, body: u32(4)}, "sftp: unsupported protocol version 4"},
		{"version 6 with extensions", packet{typ: typeVersion, body: cat(u32(6), exts)}, "sftp: unsupported protocol version 6"},
		{"short", packet{typ: typeVersion, body: []byte{0, 3}}, ErrMalformed.Error()},
		{"cut extension", packet{typ: typeVersion, body: cat(u32(3), str("a"))}, ErrMalformed.Error()},
		{"not VERSION", packet{typ: typeInit, body: u32(3)}, ErrMalformed.Error()},
	}
	for _, c := range cases {
		err := checkVersion(c.p)
		if got := errText(err); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if err := checkVersion(packet{typ: typeVersion, body: u32(4)}); !errors.Is(err, ErrUnsupportedVersion) {
		t.Errorf("version 4: %v is not ErrUnsupportedVersion", err)
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestOwnPackets(t *testing.T) {
	st := statusPacket(5, 3, "denied")
	if st.typ != typeStatus || st.id != 5 || !bytes.Equal(st.body, cat(u32(3), str("denied"), str("en"))) {
		t.Fatalf("statusPacket = %+v", st)
	}
	for _, c := range []struct {
		p   packet
		typ byte
	}{
		{packet{typ: typeRealpath, id: 8, body: appendString(nil, ".")}, typeRealpath},
		{packet{typ: typeLstat, id: 9, body: appendString(nil, "/home/a/x")}, typeLstat},
	} {
		r, err := parseRequest(c.p)
		if err != nil || c.p.typ != c.typ || r.typ != c.typ || len(r.paths) != 1 {
			t.Fatalf("own request %+v = %+v, %v", c.p, r, err)
		}
	}
}
