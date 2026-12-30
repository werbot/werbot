package pgconnector

import (
	"bytes"
	"io"
	"slices"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// unknownRows describes rows whose description the gateway does not hold:
// every value of them is checked as of an unknown type and format.
var unknownRows rowDesc

// The client side of a filtered session hands the database side, through
// the queue, the descriptions its replies fill: a statement's at its Parse,
// a portal's (with the Bind's result formats) at its Bind. Only the database
// side reads or writes their columns.

// newDesc is the description of a new statement or portal; nil when the
// session is not filtered.
func (c *clientSide) newDesc() *rowDesc {
	if !c.filtering {
		return nil
	}
	return &rowDesc{}
}

// boundFormats keeps the result formats of the Bind that made portal name.
func (c *clientSide) boundFormats(name string, formats []int16) {
	if d := c.portals[name].desc; d != nil {
		d.formats, d.formatsKnown = slices.Clone(formats), true
	}
}

// executeDescs are the descriptions of an Execute of portal name: the
// portal's, and its statement's while the database holds the portal and its
// statement is still the one it was bound from (executeOp).
func (c *clientSide) executeDescs(name string) (portal, stmt *rowDesc) {
	p, ok := c.portals[name]
	if !ok {
		return nil, nil
	}
	if s, held := c.stmts[p.stmt]; held && p.src != nil && c.known(p) && s.made == p.src {
		stmt = s.desc
	}
	return p.desc, stmt
}

// describe forwards a Describe of n (at most keepBuf) body bytes in src in a
// filtered session: its item carries the description the database's RowDescription
// fills, that of a statement or portal the database holds.
func (c *clientSide) describe(n int, src io.Reader) error {
	it := &item{kind: 'D'}
	body := make([]byte, n)
	if _, err := io.ReadFull(src, body); err != nil {
		return err
	}
	var m pgproto3.Describe
	if m.Decode(body) == nil {
		it.desc = c.describedDesc(m)
	}
	if err := c.push(it, n); err != nil {
		return err
	}
	return c.passOn('D', n, bytes.NewReader(body))
}

// describedDesc is the description of the statement or portal m describes;
// nil when the database does not hold it for this message.
func (c *clientSide) describedDesc(m pgproto3.Describe) *rowDesc {
	names := c.stmts
	if m.ObjectType == 'P' {
		names = c.portals
	}
	if v, ok := names[m.Name]; ok && c.known(v) {
		return v.desc
	}
	return nil
}

// described forwards a RowDescription of n body bytes in a filtered session
// and keeps its columns: for the statement or portal of a Describe at the
// head, else for the rows of the query that runs.
func (d *dbSide) described(n int) error {
	if n > dbproxy.MaxFilterBuffer {
		return d.lim.filter.Fail()
	}
	body, err := d.read(n)
	if err != nil {
		return err
	}
	var rd pgproto3.RowDescription
	if rd.Decode(body) != nil {
		return errMalformed
	}
	desc := descOf(&rd)
	switch it := d.head(); {
	case it == nil || it.kind != 'D':
		d.result = desc
	case it.desc != nil:
		it.desc.names, it.desc.oids = desc.names, desc.oids
	}
	if err := d.header('T', n); err != nil {
		return err
	}
	if _, err := d.w.Write(body); err != nil {
		return err
	}
	d.reply('T', body)
	return nil
}

// descOf is the description in rd, with the formats it gives.
func descOf(rd *pgproto3.RowDescription) *rowDesc {
	d := &rowDesc{names: make([]string, len(rd.Fields)), oids: make([]uint32, len(rd.Fields)),
		formats: make([]int16, len(rd.Fields)), formatsKnown: true}
	for i, f := range rd.Fields {
		d.names[i], d.oids[i], d.formats[i] = string(f.Name), f.DataTypeOID, f.Format
	}
	return d
}

// rowsDesc describes the DataRows now arriving in a filtered session: those
// of an Execute by its portal, typed by its statement when the portal was
// not described; else those of the query that runs. nil without a filter.
func (d *dbSide) rowsDesc() *rowDesc {
	if d.lim.filter == nil {
		return nil
	}
	it := d.head()
	var desc *rowDesc
	switch {
	case it == nil || it.kind != 'E':
		desc = d.result
	case it.desc != nil && it.desc.oids == nil && it.stmtDesc != nil:
		it.desc.names, it.desc.oids = it.stmtDesc.names, it.stmtDesc.oids
		desc = it.desc
	default:
		desc = it.desc
	}
	if desc == nil {
		return &unknownRows
	}
	return desc
}
