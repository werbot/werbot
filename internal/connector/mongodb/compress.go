package mongodb

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"io"
)

// decompress inflates an OP_COMPRESSED OP_MSG (noop or zlib) into a rebuilt
// OP_MSG with the client's header and without checksum, and parses it.
func decompress(c Message) (Message, error) {
	b := c.Raw[headerLen:]
	if len(b) < 9 {
		return Message{}, reject("compressed header")
	}
	original, size, id := i32(b), int(i32(b[4:])), b[8]
	switch {
	case original != OpMsg:
		return Message{}, reject(fmt.Sprintf("compressed opcode %d", original))
	case size < 0 || size > MaxMessage-headerLen:
		return Message{}, reject("uncompressed size")
	case id != compressorNoop && id != compressorZlib:
		return Message{}, reject(fmt.Sprintf("compressor %d", id))
	}
	raw, err := inflate(b[9:], id, size)
	if err != nil {
		return Message{}, err
	}
	stripChecksum(&raw)
	le.PutUint32(raw[0:], uint32(len(raw))) //nolint:gosec // ≤ MaxMessage
	copy(raw[4:12], c.Raw[4:12])
	le.PutUint32(raw[12:], uint32(OpMsg))
	m := Message{Header: Header{Length: int32(len(raw)), RequestID: c.RequestID, ResponseTo: c.ResponseTo, OpCode: OpMsg}, //nolint:gosec // ≤ MaxMessage
		Raw: raw, Compressed: true}
	if err := m.parseMsg(); err != nil {
		return Message{}, err
	}
	return m, nil
}

// inflate returns a header-sized gap followed by exactly size bytes of data;
// it reads at most size+1 bytes, and any other amount is rejected.
func inflate(data []byte, id byte, size int) ([]byte, error) {
	src := bytes.NewReader(data)
	var r io.Reader = src
	if id == compressorZlib {
		zr, err := zlib.NewReader(src)
		if err != nil {
			return nil, reject("zlib")
		}
		r = zr
	}
	raw, err := readFull(r, make([]byte, headerLen), headerLen+size)
	if err != nil {
		return nil, reject("uncompressed size")
	}
	var one [1]byte
	if n, err := io.ReadFull(r, one[:]); n != 0 || err != io.EOF || src.Len() != 0 {
		return nil, reject("uncompressed size")
	}
	return raw, nil
}

// stripChecksum clears checksumPresent of a rebuilt OP_MSG and drops the
// checksum: it covered a header the gateway rebuilt.
func stripChecksum(raw *[]byte) {
	b := *raw
	if len(b) < headerLen+8 || le.Uint32(b[headerLen:])&ChecksumPresent == 0 {
		return
	}
	le.PutUint32(b[headerLen:], le.Uint32(b[headerLen:])&^ChecksumPresent)
	*raw = b[:len(b)-4]
}
