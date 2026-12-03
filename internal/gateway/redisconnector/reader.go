package redisconnector

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"slices"

	connredis "github.com/werbot/werbot/internal/connector/redis"
)

// Bounds of one client command (Rulings G3, T7-a).
const (
	bufSize    = 64 << 10 // the client and database buffers; an inline line with its CRLF fits in one
	maxRequest = 48 << 20 // bytes of one command as the client sent it
	maxArgs    = 1 << 20  // arguments of one array command
	keepBuf    = 1 << 20  // the largest command buffer kept for the next command
	keepArgs   = 4096     // the most arguments whose slices are kept for the next command
)

// errTooLarge ends a session whose client sends a command over maxRequest.
var errTooLarge = errors.New("werbot: request exceeds 50331648 bytes")

// protocolError is a client command the reader refuses; the session ends
// with it, as Redis ends the connection.
type protocolError string

func (e protocolError) Error() string { return "Protocol error: " + string(e) }

// reader reads the commands of a client: arrays of bulk strings with
// canonical lengths only (no sign, no leading zero: what Redis accepts)
// and inline lines split as redis-cli splits them. It allocates by the
// bytes that arrived, never by a declared count or length; the args next
// returns are valid until the next call. Redcon's reader is not used: it
// loops by declared counts and panics on huge lengths (Ruling T7-a).
type reader struct {
	r    *bufio.Reader
	data []byte // the bytes of the arguments, one after another
	ends []int  // where each argument ends in data
	args [][]byte
	n    int64 // bytes of the current command
}

func newReader(r *bufio.Reader) *reader { return &reader{r: r} }

// next reads the next command; io.EOF means the client left between
// commands, io.ErrUnexpectedEOF inside one.
func (rd *reader) next() ([][]byte, error) {
	if cap(rd.data) > keepBuf {
		rd.data = nil
	}
	if cap(rd.ends) > keepArgs {
		rd.ends, rd.args = nil, nil
	}
	for {
		b, err := rd.r.Peek(1)
		if err != nil {
			return nil, err
		}
		var args [][]byte
		if b[0] == '*' {
			args, err = rd.array()
		} else {
			args, err = rd.inline()
		}
		if err != nil || len(args) > 0 {
			return args, err
		}
	}
}

// array reads an array command; an empty or null array is none.
func (rd *reader) array() ([][]byte, error) {
	line, err := rd.header("invalid multibulk length")
	if err != nil {
		return nil, err
	}
	n, ok := parseInt(line[1:])
	if !ok || n > maxArgs {
		return nil, protocolError("invalid multibulk length")
	}
	rd.n = int64(len(line)) + 2
	rd.data, rd.ends = rd.data[:0], rd.ends[:0]
	for range n {
		if err := rd.bulk(); err != nil {
			return nil, connredis.Unexpected(err)
		}
	}
	return rd.split(), nil
}

// bulk reads one bulk string argument.
func (rd *reader) bulk() error {
	line, err := rd.header("invalid bulk length")
	if err != nil {
		return err
	}
	if line[0] != '$' {
		return protocolError("expected '$', got '" + string(line[:1]) + "'")
	}
	size, ok := parseInt(line[1:])
	if !ok || size < 0 {
		return protocolError("invalid bulk length")
	}
	if rd.n += int64(len(line)) + 2 + size + 2; rd.n > maxRequest {
		return errTooLarge
	}
	if err := rd.payload(int(size)); err != nil {
		return err
	}
	rd.ends = append(rd.ends, len(rd.data))
	return nil
}

// payload appends size bytes and consumes the CRLF after them, growing
// data by at most bufSize per read.
func (rd *reader) payload(size int) error {
	for size > 0 {
		k, l := min(size, bufSize), len(rd.data)
		rd.data = slices.Grow(rd.data, k)[:l+k]
		if _, err := io.ReadFull(rd.r, rd.data[l:]); err != nil {
			return err
		}
		size -= k
	}
	end, err := rd.r.Peek(2)
	if err != nil {
		return err
	}
	if end[0] != '\r' || end[1] != '\n' {
		return protocolError("invalid bulk length")
	}
	_, _ = rd.r.Discard(2)
	return nil
}

// header reads a header line ending in CRLF; what names the protocol
// error of a malformed one.
func (rd *reader) header(what string) ([]byte, error) {
	line, err := rd.r.ReadSlice('\n')
	switch {
	case errors.Is(err, bufio.ErrBufferFull):
		return nil, protocolError(what)
	case err != nil:
		return nil, connredis.Unexpected(err)
	}
	body, ok := bytes.CutSuffix(line, crlf)
	if !ok || len(body) == 0 {
		return nil, protocolError(what)
	}
	return body, nil
}

// split is the arguments of data.
func (rd *reader) split() [][]byte {
	rd.args = rd.args[:0]
	start := 0
	for _, end := range rd.ends {
		rd.args = append(rd.args, rd.data[start:end:end])
		start = end
	}
	return rd.args
}

// inline reads an inline command: a line of at most bufSize bytes, split
// as redis-cli splits it; an empty line is none.
func (rd *reader) inline() ([][]byte, error) {
	line, err := rd.r.ReadSlice('\n')
	switch {
	case errors.Is(err, bufio.ErrBufferFull):
		return nil, protocolError("too big inline request")
	case err != nil:
		return nil, connredis.Unexpected(err)
	}
	line = bytes.TrimSuffix(line[:len(line)-1], []byte{'\r'})
	args, err := connredis.SplitArgs(string(line))
	if err != nil {
		return nil, protocolError("unbalanced quotes in request")
	}
	return args, nil
}
