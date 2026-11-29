package redisconnector

import (
	"bytes"
	"strconv"

	connredis "github.com/werbot/werbot/internal/connector/redis"
)

// buffered reads the value h whole, rewrites or masks it and writes it
// with its new length.
func (c *copier) buffered(h header) error {
	var buf bytes.Buffer
	buf.Grow(int(min(h.n, connredis.MaxLine)))
	if err := c.copyN(h.n, &buf); err != nil {
		return err
	}
	if err := c.crlf(); err != nil {
		return err
	}
	p := buf.Bytes()
	if h.typ == '!' {
		p = rewrite(p)
	}
	p = c.masked(p)
	c.write(strconv.AppendInt(append(c.dst.AvailableBuffer(), h.typ), int64(len(p)), 10)) // h.line is gone: the payload was read after it
	c.write(crlf)
	c.write(p)
	c.write(crlf)
	return nil
}

func (c *copier) masked(p []byte) []byte {
	if c.lim == nil || c.lim.mask == nil {
		return p
	}
	return c.lim.mask(p)
}

var gatewayPrefix = []byte("werbot:")

// rewrite is the database error msg with "database: " in front of its
// text when the text after the code starts with "werbot:" (any case): a
// database text never reads as the gateway's own. Otherwise it is msg.
func rewrite(msg []byte) []byte {
	i := bytes.IndexByte(msg, ' ')
	if i < 0 {
		return msg
	}
	j := i
	for j < len(msg) && msg[j] == ' ' {
		j++
	}
	if len(msg)-j < len(gatewayPrefix) || !bytes.EqualFold(msg[j:j+len(gatewayPrefix)], gatewayPrefix) {
		return msg
	}
	out := make([]byte, 0, len(msg)+len(" database: "))
	out = append(out, msg[:i]...)
	out = append(out, " database: "...)
	return append(out, msg[j:]...)
}
