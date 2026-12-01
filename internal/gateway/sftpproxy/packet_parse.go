package sftpproxy

import (
	"encoding/binary"
	"slices"
)

// request is the part of a client request the gateway reads: paths in wire
// order (SYMLINK: target, then link, as OpenSSH sends them), handles, and the
// fields handle tracking needs. data is a slice of the packet body.
type request struct {
	typ     byte
	ext     string
	paths   []string
	handles []string
	pflags  uint32
	offset  uint64
	length  uint32
	data    []byte
}

// response is the part of a target reply the gateway reads; names holds only
// the filenames of a NAME reply, data is a slice of the packet body.
type response struct {
	status uint32
	msg    string
	handle string
	data   []byte
	names  []string
}

// Field layouts of the requests: p path, h handle, f pflags, o uint64
// offset, l uint32 length, d data, a attributes, O skipped uint64,
// s skipped string.
var requestFields = map[byte]string{
	typeOpen: "pfa", typeClose: "h", typeRead: "hol", typeWrite: "hod",
	typeLstat: "p", typeFstat: "h", typeSetstat: "pa", typeFsetstat: "ha",
	typeOpendir: "p", typeReaddir: "h", typeRemove: "p", typeMkdir: "pa",
	typeRmdir: "p", typeRealpath: "p", typeStat: "p", typeRename: "pp",
	typeReadlink: "p", typeSymlink: "pp",
}

// extensionFields are the layouts of the OpenSSH extensions the gateway
// knows (OpenSSH PROTOCOL); any other extension is read by name only.
var extensionFields = map[string]string{
	"posix-rename@openssh.com":       "pp",
	"hardlink@openssh.com":           "pp",
	"statvfs@openssh.com":            "p",
	"expand-path@openssh.com":        "p",
	"lsetstat@openssh.com":           "pa",
	"fstatvfs@openssh.com":           "h",
	"fsync@openssh.com":              "h",
	"copy-data":                      "hOOhO",
	"limits@openssh.com":             "",
	"home-directory":                 "s",
	"users-groups-by-id@openssh.com": "ss",
}

// parseRequest reads a client request (types 3–20 and EXTENDED only, Ruling
// G13). A string past the body, bytes after the last field, any other type or
// an extension name with NUL or a control byte (Ruling T4-b) is
// ErrMalformed; an unknown extension keeps only its name.
func parseRequest(p packet) (request, error) {
	r := request{typ: p.typ}
	d := decoder{b: p.body}
	layout, ok := requestFields[p.typ]
	if p.typ == typeExtended {
		name := d.bytes()
		if slices.ContainsFunc(name, func(c byte) bool { return c < ' ' || c == 0x7f }) {
			return request{}, ErrMalformed // NUL or a control byte (Ruling T4-b)
		}
		r.ext = string(name)
		if layout, ok = extensionFields[r.ext]; !ok && !d.bad {
			return r, nil
		}
	}
	if !ok {
		return request{}, ErrMalformed
	}
	for _, f := range []byte(layout) {
		d.field(f, &r)
	}
	if err := d.end(); err != nil {
		return request{}, err
	}
	return r, nil
}

// parseResponse reads a target reply (types 101–105 and EXTENDED_REPLY
// only, Ruling G13); anything else, or a reply not ending at its last field,
// is ErrMalformed.
func parseResponse(p packet) (response, error) {
	var r response
	d := decoder{b: p.body}
	switch p.typ {
	case typeStatus:
		r.status, r.msg = d.u32(), string(d.bytes())
		d.bytes() // language tag
	case typeHandle:
		r.handle = string(d.bytes())
	case typeData:
		r.data = d.bytes()
	case typeName:
		r.names = d.names()
	case typeAttrs:
		d.attrs()
	case typeExtendedReply:
		r.data, d.b = d.b, nil
	default:
		return response{}, ErrMalformed
	}
	if err := d.end(); err != nil {
		return response{}, err
	}
	return r, nil
}

// decoder reads SSH wire fields from b; the first short read marks it bad,
// and every later read returns zero values.
type decoder struct {
	b   []byte
	bad bool
}

// end is ErrMalformed when a read failed or bytes remain.
func (d *decoder) end() error {
	if d.bad || len(d.b) > 0 {
		return ErrMalformed
	}
	return nil
}

// take consumes n bytes.
func (d *decoder) take(n uint32) []byte {
	if d.bad || uint64(n) > uint64(len(d.b)) {
		d.bad = true
		return nil
	}
	v := d.b[:n:n]
	d.b = d.b[n:]
	return v
}

func (d *decoder) u32() uint32 {
	if v := d.take(4); v != nil {
		return binary.BigEndian.Uint32(v)
	}
	return 0
}

func (d *decoder) u64() uint64 {
	if v := d.take(8); v != nil {
		return binary.BigEndian.Uint64(v)
	}
	return 0
}

// bytes reads an SSH string without copying it.
func (d *decoder) bytes() []byte { return d.take(d.u32()) }

// field reads one field of a request layout into r.
func (d *decoder) field(f byte, r *request) {
	switch f {
	case 'p':
		r.paths = append(r.paths, string(d.bytes()))
	case 'h':
		r.handles = append(r.handles, string(d.bytes()))
	case 'f':
		r.pflags = d.u32()
	case 'o':
		r.offset = d.u64()
	case 'l':
		r.length = d.u32()
	case 'd':
		r.data = d.bytes()
	case 'a':
		d.attrs()
	case 'O':
		d.take(8)
	case 's':
		d.bytes()
	}
}

// Attribute flags of SFTP v3; maxExtendedAttrs bounds the extended pairs.
const (
	attrSize         = 0x1
	attrUIDGID       = 0x2
	attrPermissions  = 0x4
	attrACModTime    = 0x8
	attrExtended     = 0x80000000
	maxExtendedAttrs = 64
)

// attrs skips a v3 attribute block; an unknown flag or more than
// maxExtendedAttrs extended pairs mark the decoder bad.
func (d *decoder) attrs() {
	flags := d.u32()
	if flags&^(attrSize|attrUIDGID|attrPermissions|attrACModTime|attrExtended) != 0 {
		d.bad = true
		return
	}
	for _, f := range []struct {
		flag uint32
		size uint32
	}{{attrSize, 8}, {attrUIDGID, 8}, {attrPermissions, 4}, {attrACModTime, 8}} {
		if flags&f.flag != 0 {
			d.take(f.size)
		}
	}
	if flags&attrExtended == 0 {
		return
	}
	n := d.u32()
	if n > maxExtendedAttrs {
		d.bad = true
		return
	}
	for range n {
		d.bytes() // type
		d.bytes() // data
	}
}

// names reads the filenames of a NAME reply; a count the body does not hold
// fails on the first missing entry.
func (d *decoder) names() []string {
	n := d.u32()
	var names []string
	for i := uint32(0); i < n && !d.bad; i++ {
		names = append(names, string(d.bytes()))
		d.bytes() // longname
		d.attrs()
	}
	return names
}
