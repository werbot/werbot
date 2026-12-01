package sftpproxy

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"maps"
	"slices"
	"time"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

// handle is an open handle: the allowed OPEN or OPENDIR, and its transfer
// so far. sum hashes the bytes from offset 0 while they stay sequential.
// revoked is the message of a recheck that denied the open.
type handle struct {
	*checked
	at                         time.Time
	sum                        hash.Hash
	next                       uint64
	bytes                      int64
	reads, writes, broken, eof bool
	revoked                    string
}

// fresh reports OPEN pflags that leave the file empty before the writes:
// TRUNC, or CREAT with EXCL.
func fresh(pflags uint32) bool {
	return pflags&pflagTrunc != 0 || pflags&(pflagCreat|pflagExcl) == pflagCreat|pflagExcl
}

// feed adds data at off to the transfer; data that does not continue the
// bytes before it breaks the sequence.
func (h *handle) feed(off uint64, data []byte) {
	if h.broken || off != h.next {
		h.broken = true
		return
	}
	h.sum.Write(data)
	h.next += uint64(len(data))
}

// digest is the hex SHA-256 of a complete transfer (Ruling G12): bytes in
// one direction, sequential from offset 0, and either reads up to a READ at
// the end answered EOF or writes into a file the OPEN left empty.
func (h *handle) digest() string {
	complete := h.reads != h.writes && (h.reads && h.eof || h.writes && h.fresh)
	if h.broken || !complete || h.bytes == 0 {
		return ""
	}
	return hex.EncodeToString(h.sum.Sum(nil))
}

// touch breaks the transfer of every open handle whose file the allowed op
// c may change besides the handle's own WRITEs: a write access to its path
// (Ruling T5-c), fsync excepted. A write OPEN of such a file starts broken
// as well.
func (p *proxy) touch(c *checked) {
	if c.op.Name == "fsync@openssh.com" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ref := range c.op.Paths {
		if ref.Access != shellclass.AccessWrite {
			continue
		}
		for _, h := range p.handles {
			if h.op.Paths[0].Path == ref.Path {
				h.broken, c.shared = true, true
			}
		}
	}
}

// handlesFull reports MaxHandles handles open or being opened.
func (p *proxy) handlesFull() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.handles)+p.opening >= MaxHandles
}

// track notes the handle of an unchecked request; WRITE data is hashed here,
// before the next read reuses the buffer.
func (p *proxy) track(c *call, r request) {
	if len(r.handles) == 0 {
		return
	}
	c.handle, c.offset, c.length = r.handles[0], r.offset, int64(len(r.data))
	if r.typ != typeWrite {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if h := p.handles[c.handle]; h != nil {
		h.writes = true
		h.feed(r.offset, r.data)
	}
}

// account applies the target's reply (typ, r) to c to the session and
// returns the querylog line it completes, if any; mu is held.
func (p *proxy) account(c *call, typ byte, r response) *dbproxy.Entry {
	fail := failure(typ, r)
	switch {
	case c.op != nil && (c.typ == typeOpen || c.typ == typeOpendir):
		return p.opened(c, typ, r, fail)
	case c.op != nil:
		e := p.entry(c.op, c.at, fail)
		return &e
	case c.typ == typeRead:
		p.read(c, typ, r)
	case c.typ == typeWrite:
		p.written(c, fail)
	case c.typ == typeClose:
		return p.closeHandle(c.handle, fail)
	}
	return nil
}

// opened applies the reply to an allowed OPEN or OPENDIR: a handle is
// tracked until its CLOSE; a refusal is logged now.
func (p *proxy) opened(c *call, typ byte, r response, fail string) *dbproxy.Entry {
	p.opening--
	if typ == typeHandle {
		p.handles[r.handle] = &handle{checked: c.op, at: c.at, sum: sha256.New(), broken: c.op.shared}
		return nil
	}
	e := p.entry(c.op, c.at, fail)
	return &e
}

// written applies a WRITE reply: the bytes count once the target wrote
// them; a failed write breaks the sequence.
func (p *proxy) written(c *call, fail string) {
	switch h := p.handles[c.handle]; {
	case h == nil:
	case fail != "":
		h.broken = true
	default:
		h.bytes += c.length
	}
}

// read applies a READ reply: data at the transfer's end is hashed; EOF at
// the end completes a read.
func (p *proxy) read(c *call, typ byte, r response) {
	h := p.handles[c.handle]
	switch {
	case h == nil:
	case typ == typeData:
		h.reads = true
		h.bytes += int64(len(r.data))
		h.feed(c.offset, r.data)
	case typ == typeStatus && r.status == fxEOF && c.offset == h.next:
		h.eof = true
	}
}

// closeHandle drops handle hs after its CLOSE and returns its open's line;
// a revoked handle's line carries the revocation as its error.
func (p *proxy) closeHandle(hs, fail string) *dbproxy.Entry {
	h := p.handles[hs]
	if h == nil {
		return nil
	}
	delete(p.handles, hs)
	if fail == "" {
		fail = h.revoked
	}
	e := p.entry(h.checked, h.at, fail)
	e.Bytes = h.bytes
	if fail == "" {
		e.SHA256 = h.digest()
	}
	return &e
}

// failure is the error text of a STATUS reply other than OK, else "".
func failure(typ byte, r response) string {
	switch {
	case typ != typeStatus || r.status == fxOK:
		return ""
	case r.msg == "":
		return fmt.Sprintf("status %d", r.status)
	}
	return r.msg
}

// entry is the querylog line of an allowed op started at at.
func (p *proxy) entry(c *checked, at time.Time, fail string) dbproxy.Entry {
	e := dbproxy.Entry{
		T: at.Sub(p.start), Kind: "file", Text: c.op.Text(), Decision: "allow", PolicyIDs: c.v.PolicyIDs,
		DurationUS: time.Since(at).Microseconds(), Error: fail,
	}
	for _, cl := range c.op.Classes {
		e.Classes = append(e.Classes, string(cl))
	}
	if c.v.ApprovalID != "" {
		e.Decision = "approval"
	}
	return e
}

// denied is the deny line of c with msg as its error. An op the gateway
// refused itself carries the client's raw paths quoted (Ruling T5-a), or
// none when a client path failed pathOK.
func (p *proxy) denied(c *checked, at time.Time, msg string) dbproxy.Entry {
	e := p.entry(c, at, msg)
	e.Decision = "deny"
	return e
}

// logUnclosed logs the handles still open at the end, in open order.
func (p *proxy) logUnclosed() {
	p.mu.Lock()
	hs := slices.SortedFunc(maps.Values(p.handles), func(a, b *handle) int { return a.at.Compare(b.at) })
	clear(p.handles)
	p.mu.Unlock()
	for _, h := range hs {
		e := p.entry(h.checked, h.at, "handle not closed")
		e.Bytes = h.bytes
		p.g.Log(e)
	}
}
