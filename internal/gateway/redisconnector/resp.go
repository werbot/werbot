// Package redisconnector is the gateway connector of the "redis" resource
// type: it checks every command of a RESP2 or RESP3 session and streams
// the database's replies back.
package redisconnector

import (
	"bufio"
	"errors"
	"strconv"
)

// Reply bounds of copyReply.
const (
	maxDepth  = 128       // nested aggregates and attributes
	maxLine   = 64 << 10  // a line with its type byte, without CRLF
	maxBulk   = 512 << 20 // Redis proto-max-bulk-len default
	maxMasked = 48 << 20  // a masked value of a session without a result limit
)

var (
	errStreamedRESP3 = errors.New("redis: streamed RESP3 types are not supported")
	errReply         = errors.New("redis: malformed reply")
	errDepth         = errors.New("redis: reply nesting exceeds 128")
	errLine          = errors.New("redis: reply line exceeds 65536 bytes")
)

// replyLimit bounds and masks the replies of one session. max is the
// agent's max_result_bytes (0: no limit) and used the bytes of the current
// reply; resp3 picks the null that replaces an element past the limit;
// mask (nil: none) masks every bulk, simple, verbatim and error value. A
// nil *replyLimit copies the replies as they are.
type replyLimit struct {
	max, used int64
	resp3     bool
	mask      func([]byte) []byte
}

// bound is the byte count the limit's error names.
func (l *replyLimit) bound() int64 {
	if l.max > 0 {
		return l.max
	}
	return maxMasked
}

// kind is the shape of a RESP type.
type kind uint8

const (
	kindLine  kind = iota + 1 // + - : _ , # (
	kindBulk                  // $ = !
	kindArray                 // * ~ >: n elements
	kindPairs                 // % |: 2n elements
)

var kinds = [256]kind{
	'+': kindLine, '-': kindLine, ':': kindLine, '_': kindLine, ',': kindLine, '#': kindLine, '(': kindLine,
	'$': kindBulk, '=': kindBulk, '!': kindBulk,
	'*': kindArray, '~': kindArray, '>': kindArray,
	'%': kindPairs, '|': kindPairs,
}

var crlf = []byte("\r\n")

// header is the first line of an element: its type, kind and declared
// length or count (0 for a line type).
type header struct {
	line []byte // valid until the next read from src
	typ  byte
	kind kind
	n    int64
}

// copier copies one reply.
type copier struct {
	dst   *bufio.Writer
	src   *bufio.Reader
	lim   *replyLimit
	n     int64 // bytes read from src
	over  bool  // the limit was passed: every later element is replaced
	told  bool  // the limit's error took its element's place
	quiet bool  // consuming a replaced element: nothing is written
	werr  error // the first write error
}

// copyReply copies one complete reply from src to dst: the attributes
// before it travel with it and bulk values stream through without a
// buffer, except masked ones. push reports a RESP3 push frame (">"); n is
// the bytes read from src. With lim, an element whose bytes pass lim.max
// is replaced by "-ERR werbot: result exceeds <max> bytes" and read to its
// end, every later element by a null; counts stay as declared. A database
// error whose text after its code starts with "werbot:" gets "database: "
// in front. io.EOF means no reply started; a reply cut short is
// io.ErrUnexpectedEOF.
func copyReply(dst *bufio.Writer, src *bufio.Reader, lim *replyLimit) (push bool, n int64, err error) {
	if lim != nil {
		lim.used = 0
	}
	c := copier{dst: dst, src: src, lim: lim}
	typ, err := c.value(0)
	if err == nil {
		err = c.werr
	}
	return typ == '>', c.n, err
}

// value copies one element and the attributes before it; typ is the
// element's type.
func (c *copier) value(depth int) (byte, error) {
	for {
		line, err := c.line()
		if err != nil {
			return 0, err
		}
		typ := line[0]
		if err := c.elem(line, depth); err != nil || typ != '|' {
			return typ, err
		}
	}
}

// elem copies the element whose first line is line, or replaces it.
func (c *copier) elem(line []byte, depth int) error {
	h := header{line: line, typ: line[0], kind: kinds[line[0]]}
	if h.kind == 0 {
		return errReply
	}
	if h.kind != kindLine {
		var err error
		if h.n, err = length(h.typ, line[1:]); err != nil {
			return err
		}
	}
	cost := int64(len(line)) + 2
	if h.kind == kindBulk && h.n >= 0 {
		cost += h.n + 2
	}
	if c.replaces(h, cost) {
		return c.replace(h, depth)
	}
	if c.lim != nil && !c.quiet {
		c.lim.used += cost
	}
	return c.body(h, depth)
}

// replaces reports whether the element h of cost bytes is replaced: the
// limit was passed before or by it, or it is a value too large to mask.
func (c *copier) replaces(h header, cost int64) bool {
	l := c.lim
	switch {
	case l == nil || c.quiet:
		return false
	case c.over:
		return true
	case l.max > 0:
		return l.used+cost > l.max
	}
	return l.mask != nil && h.kind == kindBulk && h.n > maxMasked
}

// replace writes the replacement of h and consumes h. An attribute gets
// none: its element takes the error or the null. A top-level push frame
// keeps its frame around the replacement: it answers no command, and an
// error or null alone would be taken as the reply of one.
func (c *copier) replace(h header, depth int) error {
	c.over = true
	if h.typ == '>' && depth == 0 {
		c.writeString(">1\r\n")
	}
	if h.typ != '|' {
		c.placeholder(h.kind)
	}
	c.quiet = true
	err := c.body(h, depth)
	c.quiet = false
	return err
}

// placeholder writes the limit's error the first time, then a null.
func (c *copier) placeholder(k kind) {
	switch {
	case !c.told:
		c.told = true
		c.writeString("-ERR werbot: result exceeds ")
		c.writeString(strconv.FormatInt(c.lim.bound(), 10))
		c.writeString(" bytes\r\n")
	case c.lim.resp3:
		c.writeString("_\r\n")
	case k >= kindArray:
		c.writeString("*-1\r\n")
	default:
		c.writeString("$-1\r\n")
	}
}

func (c *copier) body(h header, depth int) error {
	switch h.kind {
	case kindLine:
		c.scalar(h)
		return nil
	case kindBulk:
		return c.bulk(h)
	}
	return c.aggregate(h, depth+1)
}

func (c *copier) scalar(h header) {
	if c.quiet {
		return
	}
	body := h.line[1:]
	switch h.typ {
	case '-':
		body = c.masked(rewrite(body))
	case '+':
		body = c.masked(body)
	}
	c.write(h.line[:1])
	c.write(body)
	c.write(crlf)
}

func (c *copier) bulk(h header) error {
	switch {
	case h.n < 0:
		c.writeLine(h.line)
		return nil
	case !c.quiet && (h.typ == '!' || (c.lim != nil && c.lim.mask != nil)):
		return c.buffered(h)
	}
	c.writeLine(h.line)
	if err := c.copyN(h.n, nil); err != nil {
		return err
	}
	if err := c.crlf(); err != nil {
		return err
	}
	c.write(crlf)
	return nil
}

func (c *copier) aggregate(h header, depth int) error {
	if depth > maxDepth {
		return errDepth
	}
	c.writeLine(h.line)
	per := 1
	if h.kind == kindPairs {
		per = 2
	}
	for range h.n {
		for range per {
			if _, err := c.value(depth); err != nil {
				return err
			}
		}
	}
	return nil
}
