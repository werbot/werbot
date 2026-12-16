// Package mysqlconnector is the gateway connector of the "mysql" resource
// type (MySQL and MariaDB): it speaks the client/server protocol on both
// sides and relays the database's replies packet by packet.
package mysqlconnector

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"slices"

	"github.com/go-mysql-org/go-mysql/mysql"
)

// maxPayload is the longest payload of one packet; a longer payload goes on
// in the packets that follow, the last one shorter.
const maxPayload = mysql.MaxPayloadLen

var (
	errPacketTooLarge = errors.New("werbot: packet too large")
	errLocalInfile    = errors.New("werbot: LOAD DATA LOCAL is not allowed")
	errMalformed      = errors.New("malformed mysql packet")
)

// readPacket reads one client packet whole into buf (grown as the bytes
// arrive, so a length the stream does not hold allocates nothing): a
// payload of maxPayload bytes, which needs more packets, is
// errPacketTooLarge. A stream that ends before a packet is io.EOF, within
// one io.ErrUnexpectedEOF.
func readPacket(r *bufio.Reader, buf []byte) (seq byte, p []byte, err error) {
	h, err := r.Peek(4)
	if err != nil {
		if len(h) > 0 && err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, buf, err
	}
	n, seq := packetLen(h), h[3]
	if n == maxPayload {
		return seq, buf, errPacketTooLarge
	}
	_, _ = r.Discard(4)
	p, err = readFull(r, buf, n)
	return seq, p, err
}

// packetLen is the payload length of the packet header h.
func packetLen(h []byte) int { return int(h[0]) | int(h[1])<<8 | int(h[2])<<16 }

// readFull reads n bytes from r into buf, growing it at most twofold per
// read; io.EOF within the bytes is io.ErrUnexpectedEOF.
func readFull(r *bufio.Reader, buf []byte, n int) ([]byte, error) {
	p := buf[:0]
	for len(p) < n {
		if len(p) == cap(p) {
			p = slices.Grow(p, min(n-len(p), max(cap(p), 4096)))
		}
		m, err := io.ReadFull(r, p[len(p):min(n, cap(p))])
		p = p[:len(p)+m]
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return p, err
		}
	}
	return p, nil
}

// writePacket writes p as one packet with sequence id seq; p must fit one
// packet. It does not flush.
func writePacket(w *bufio.Writer, seq byte, p []byte) error {
	if err := writeHeader(w, len(p), seq); err != nil {
		return err
	}
	_, err := w.Write(p)
	return err
}

// writeErr writes an ERR packet: code, the 5-byte SQLSTATE state and msg.
// It does not flush.
func writeErr(w *bufio.Writer, seq byte, code uint16, state, msg string) error {
	if err := writeHeader(w, 1+2+1+len(state)+len(msg), seq); err != nil {
		return err
	}
	_, _ = w.Write(append(binary.LittleEndian.AppendUint16(append(w.AvailableBuffer(), mysql.ERR_HEADER), code), '#'))
	_, _ = w.WriteString(state)
	_, err := w.WriteString(msg) // bufio.Writer errors stick: the last write reports any
	return err
}

// writeHeader writes the header of a packet of payload n; one that does not
// fit one packet is errPacketTooLarge.
func writeHeader(w *bufio.Writer, n int, seq byte) error {
	if n < 0 || n >= maxPayload {
		return errPacketTooLarge
	}
	_, err := w.Write(binary.LittleEndian.AppendUint32(w.AvailableBuffer(), uint32(n)|uint32(seq)<<24))
	return err
}

// lenenc is the length-encoded integer at the start of b and its width;
// false when b holds none (NULL 0xfb, the invalid 0xff, too few bytes).
func lenenc(b []byte) (v uint64, w int, ok bool) {
	if len(b) == 0 || b[0] == 0xff {
		return 0, 0, false
	}
	var head [9]byte // go-mysql reads the width the first byte names without a bounds check
	copy(head[:], b)
	v, null, w := mysql.LengthEncodedInt(head[:])
	return v, w, !null && w <= len(b)
}

// lenencBytes splits the length-encoded string at the start of b from the
// rest; false when b holds none.
func lenencBytes(b []byte) (s, rest []byte, ok bool) {
	v, w, ok := lenenc(b)
	if !ok || v > uint64(len(b[w:])) {
		return nil, nil, false
	}
	return b[w:][:v], b[w:][v:], true
}

// okStatus is the server status of the OK packet b.
func okStatus(b []byte) (uint16, bool) {
	b = b[1:]
	for range 2 { // affected rows, last insert id
		_, w, ok := lenenc(b)
		if !ok {
			return 0, false
		}
		b = b[w:]
	}
	if len(b) < 2 {
		return 0, false
	}
	return binary.LittleEndian.Uint16(b), true
}

// parseErr splits the ERR packet b; one without the SQLSTATE marker gets
// HY000.
func parseErr(b []byte) (code uint16, state, msg []byte, ok bool) {
	if len(b) < 3 {
		return 0, nil, nil, false
	}
	code = binary.LittleEndian.Uint16(b[1:3])
	if len(b) >= 9 && b[3] == '#' {
		return code, b[4:9], b[9:], true
	}
	return code, []byte("HY000"), b[3:], true
}

// field is what a row hook knows of a column of a result set: its name,
// type and whether it is UNSIGNED.
type field struct {
	name     string
	typ      byte
	unsigned bool
}

// fieldOf reads the column definition def: past six length-encoded strings
// (the fifth its name), the fixed fields (length 0x0c, charset, column
// length) precede its type and flags.
func fieldOf(def []byte) (field, bool) {
	var name []byte
	for i := range 6 {
		s, rest, ok := lenencBytes(def)
		if !ok {
			return field{}, false
		}
		if i == 4 {
			name = s
		}
		def = rest
	}
	if len(def) < 10 || def[0] != 0x0c {
		return field{}, false
	}
	return field{name: string(name), typ: def[7], unsigned: binary.LittleEndian.Uint16(def[8:10])&mysql.UNSIGNED_FLAG != 0}, true
}
