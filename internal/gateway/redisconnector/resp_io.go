package redisconnector

import (
	"bufio"
	"bytes"
	"errors"
	"io"
)

// length is the declared length or count of an element of type typ.
func length(typ byte, b []byte) (int64, error) {
	if len(b) > 0 && b[0] == '?' {
		return 0, errStreamedRESP3
	}
	n, ok := parseInt(b)
	if !ok || (n == -1 && typ != '$' && typ != '*') {
		return 0, errReply
	}
	return n, bounded(typ, n)
}

// bounded checks the declared length n of a value of type typ.
func bounded(typ byte, n int64) error {
	switch {
	case typ == '!' && n > maxLine:
		return errLine // a blob error is read whole
	case kinds[typ] == kindBulk && n > maxBulk:
		return errReply
	}
	return nil
}

// parseInt parses a declared length or count: -1, or at most 18 decimal
// digits without a leading zero. Only the canonical form passes, so a
// value written again with its length keeps its bytes.
func parseInt(b []byte) (int64, bool) {
	if string(b) == "-1" {
		return -1, true
	}
	if len(b) == 0 || len(b) > 18 || (b[0] == '0' && len(b) > 1) {
		return 0, false
	}
	var n int64
	for _, d := range b {
		if d < '0' || d > '9' {
			return 0, false
		}
		n = n*10 + int64(d-'0')
	}
	return n, true
}

// line reads the next line without its CRLF; the slice is valid until the
// next read from src.
func (c *copier) line() ([]byte, error) {
	line, err := c.src.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		line, err = longLine(c.src, line)
	}
	c.n += int64(len(line))
	body := bytes.TrimSuffix(line, crlf)
	switch {
	case len(line) > maxLine+2 || (err != nil && len(line) > maxLine):
		return nil, errLine
	case errors.Is(err, io.EOF) && c.n == 0:
		return nil, io.EOF
	case err != nil:
		return nil, unexpected(err)
	case len(body) == len(line) || len(body) == 0:
		return nil, errReply
	}
	return body, nil
}

// longLine reads the rest of a line longer than r's buffer, up to just
// past the line bound.
func longLine(r *bufio.Reader, head []byte) ([]byte, error) {
	line, err := bytes.Clone(head), bufio.ErrBufferFull
	for errors.Is(err, bufio.ErrBufferFull) && len(line) <= maxLine+2 {
		var more []byte
		more, err = r.ReadSlice('\n')
		line = append(line, more...)
	}
	return line, err
}

// copyN moves n payload bytes from src to dst, or to buf when it is set;
// when quiet they go nowhere.
func (c *copier) copyN(n int64, buf *bytes.Buffer) error {
	for n > 0 {
		if c.werr != nil {
			return c.werr
		}
		if c.src.Buffered() == 0 {
			if _, err := c.src.Peek(1); err != nil {
				return unexpected(err)
			}
		}
		k := int(min(n, int64(c.src.Buffered())))
		p, _ := c.src.Peek(k)
		if buf != nil {
			buf.Write(p)
		} else {
			c.write(p)
		}
		_, _ = c.src.Discard(k)
		c.n += int64(k)
		n -= int64(k)
	}
	return nil
}

// crlf consumes the CRLF that ends a bulk value.
func (c *copier) crlf() error {
	p, err := c.src.Peek(2)
	if err != nil {
		return unexpected(err)
	}
	if p[0] != '\r' || p[1] != '\n' {
		return errReply
	}
	_, _ = c.src.Discard(2)
	c.n += 2
	return nil
}

func (c *copier) writeLine(line []byte) {
	c.write(line)
	c.write(crlf)
}

func (c *copier) write(p []byte) {
	if c.quiet || c.werr != nil {
		return
	}
	_, c.werr = c.dst.Write(p)
}

func (c *copier) writeByte(b byte) {
	if c.quiet || c.werr != nil {
		return
	}
	c.werr = c.dst.WriteByte(b)
}

func (c *copier) writeString(s string) {
	if c.quiet || c.werr != nil {
		return
	}
	_, c.werr = c.dst.WriteString(s)
}

// unexpected turns io.EOF inside a reply into io.ErrUnexpectedEOF.
func unexpected(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}
