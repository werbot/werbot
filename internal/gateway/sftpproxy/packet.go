// Package sftpproxy relays SFTP version 3 between an SSH client and the
// target's sftp-server, checking each file operation on the path the target
// resolves. This file holds the packet framing.
package sftpproxy

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Protocol limits. MaxPacket bounds the length field (the bytes after it);
// MaxInFlight the client requests awaiting a reply; MaxHandles the open
// handles of a session.
const (
	MaxPacket       = 256 << 10
	MaxInFlight     = 64
	MaxHandles      = 1024
	ProtocolVersion = 3
)

// Errors that end the session: a packet over MaxPacket, a packet that does
// not parse, more than MaxInFlight client requests awaiting a reply, and a
// target VERSION other than 3 (its text then ends with the version).
var (
	ErrPacketTooLarge     = errors.New("sftp: packet too large")
	ErrMalformed          = errors.New("sftp: malformed packet")
	ErrTooManyRequests    = errors.New("sftp: too many requests in flight")
	ErrUnsupportedVersion = errors.New("sftp: unsupported protocol version")
)

// Packet types of draft-ietf-secsh-filexfer-02.
const (
	typeInit          = 1
	typeVersion       = 2
	typeOpen          = 3
	typeClose         = 4
	typeRead          = 5
	typeWrite         = 6
	typeLstat         = 7
	typeFstat         = 8
	typeSetstat       = 9
	typeFsetstat      = 10
	typeOpendir       = 11
	typeReaddir       = 12
	typeRemove        = 13
	typeMkdir         = 14
	typeRmdir         = 15
	typeRealpath      = 16
	typeStat          = 17
	typeRename        = 18
	typeReadlink      = 19
	typeSymlink       = 20
	typeStatus        = 101
	typeHandle        = 102
	typeData          = 103
	typeName          = 104
	typeAttrs         = 105
	typeExtended      = 200
	typeExtendedReply = 201
)

// packet is one SFTP packet. body follows the id; INIT and VERSION have no
// id, their body follows the type.
type packet struct {
	typ  byte
	id   uint32
	body []byte
}

// hasID reports whether packets of type typ carry a request id.
func hasID(typ byte) bool { return typ != typeInit && typ != typeVersion }

// readPacket reads one packet into buf and returns it with the frame (length
// field included), whose array the next call reuses; the packet's body is a
// slice of that frame. buf grows as the bytes arrive, so a length the stream
// does not hold allocates nothing, and never past 4+MaxPacket. A length of 0
// or one too short for the id is ErrMalformed, over MaxPacket
// ErrPacketTooLarge (the body is not read). A stream that ends before a
// packet is io.EOF, within one io.ErrUnexpectedEOF.
func readPacket(r io.Reader, buf []byte) (packet, []byte, error) {
	frame := buf[:0]
	if cap(frame) < 4 {
		frame = make([]byte, 0, 4096)
	}
	frame = frame[:4]
	if _, err := io.ReadFull(r, frame); err != nil {
		return packet{}, frame[:0], err
	}
	n := binary.BigEndian.Uint32(frame)
	switch {
	case n == 0:
		return packet{}, frame, ErrMalformed
	case n > MaxPacket:
		return packet{}, frame, ErrPacketTooLarge
	}
	frame, err := readFull(r, frame, 4+int(n))
	if err != nil {
		return packet{}, frame, err
	}
	p, err := decodeFrame(frame)
	return p, frame, err
}

// readFull reads p up to n bytes, growing it at most twofold per read;
// io.EOF within the bytes is io.ErrUnexpectedEOF.
func readFull(r io.Reader, p []byte, n int) ([]byte, error) {
	for len(p) < n {
		if len(p) == cap(p) {
			q := make([]byte, len(p), min(n, 2*cap(p)))
			copy(q, p)
			p = q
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

// decodeFrame splits a whole frame into type, id and body.
func decodeFrame(frame []byte) (packet, error) {
	p := packet{typ: frame[4], body: frame[5:]}
	if !hasID(p.typ) {
		return p, nil
	}
	if len(p.body) < 4 {
		return packet{}, ErrMalformed
	}
	p.id, p.body = binary.BigEndian.Uint32(p.body), p.body[4:]
	return p, nil
}

// writePacket writes p as one frame in a single Write; a frame over
// MaxPacket is ErrPacketTooLarge and nothing is written.
func writePacket(w io.Writer, p packet) error {
	n := 1 + len(p.body)
	if hasID(p.typ) {
		n += 4
	}
	if n > MaxPacket {
		return ErrPacketTooLarge
	}
	frame := binary.BigEndian.AppendUint32(make([]byte, 0, 4+n), uint32(n))
	frame = append(frame, p.typ)
	if hasID(p.typ) {
		frame = binary.BigEndian.AppendUint32(frame, p.id)
	}
	_, err := w.Write(append(frame, p.body...))
	return err
}

// setID rewrites the id of raw, a whole frame of a packet type with an id
// (as readPacket returns it), in place.
func setID(raw []byte, id uint32) { binary.BigEndian.PutUint32(raw[5:9], id) }

// appendString appends s as an SSH string (uint32 length, bytes).
func appendString(b []byte, s string) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(s))) //nolint:gosec // strings of a packet ≤ MaxPacket
	return append(b, s...)
}

// statusPacket is a STATUS reply with language tag "en".
func statusPacket(id, code uint32, msg string) packet {
	body := binary.BigEndian.AppendUint32(nil, code)
	return packet{typ: typeStatus, id: id, body: appendString(appendString(body, msg), "en")}
}

// realpathPacket is the gateway's own REALPATH request.
func realpathPacket(id uint32, path string) packet {
	return packet{typ: typeRealpath, id: id, body: appendString(nil, path)}
}

// lstatPacket is the gateway's own LSTAT request.
func lstatPacket(id uint32, path string) packet {
	return packet{typ: typeLstat, id: id, body: appendString(nil, path)}
}

// checkVersion checks the target's VERSION packet: well formed, with
// protocol version 3.
func checkVersion(p packet) error {
	if p.typ != typeVersion {
		return ErrMalformed
	}
	d := decoder{b: p.body}
	v := d.u32()
	for len(d.b) > 0 && !d.bad {
		d.bytes() // extension name
		d.bytes() // extension data
	}
	if err := d.end(); err != nil {
		return err
	}
	if v != ProtocolVersion {
		return fmt.Errorf("%w %d", ErrUnsupportedVersion, v)
	}
	return nil
}
