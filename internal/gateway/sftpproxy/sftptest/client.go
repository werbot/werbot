// Package sftptest is a minimal SFTP version 3 client for tests: one request
// at a time, each reply read before the next request. It is for _test.go
// files only and imports only the standard library.
package sftptest

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Packet types and OPEN pflags of draft-ietf-secsh-filexfer-02.
const (
	typeInit     = 1
	typeVersion  = 2
	typeOpen     = 3
	typeClose    = 4
	typeRead     = 5
	typeWrite    = 6
	typeLstat    = 7
	typeFsetstat = 10
	typeRemove   = 13
	typeMkdir    = 14
	typeStat     = 17
	typeRename   = 18
	typeSymlink  = 20
	typeStatus   = 101
	typeHandle   = 102
	typeData     = 103
	typeAttrs    = 105
	typeExtended = 200

	FlagRead  = 0x1
	FlagWrite = 0x2
	FlagCreat = 0x8
	FlagTrunc = 0x10
	FlagExcl  = 0x20
)

// maxReply bounds a reply the client reads.
const maxReply = 1 << 20

// StatusError is a STATUS reply other than OK.
type StatusError struct {
	Code uint32
	Msg  string
}

func (e *StatusError) Error() string { return fmt.Sprintf("sftp status %d: %s", e.Code, e.Msg) }

// Client is an SFTP version 3 client on rw.
type Client struct {
	rw io.ReadWriter
	id uint32
}

// NewClient sends INIT version 3 and reads the VERSION reply.
func NewClient(rw io.ReadWriter) (*Client, error) {
	c := &Client{rw: rw}
	typ, body, err := c.Raw([]byte{typeInit, 0, 0, 0, 3})
	switch {
	case err != nil:
		return nil, err
	case typ != typeVersion || len(body) < 4:
		return nil, fmt.Errorf("sftptest: reply %d to INIT", typ)
	case binary.BigEndian.Uint32(body) != 3:
		return nil, fmt.Errorf("sftptest: version %d", binary.BigEndian.Uint32(body))
	}
	return c, nil
}

// Raw writes p (type, then the rest of the packet) as one frame and reads one
// reply: its type and the bytes after the type (the id first, for types that
// have one).
func (c *Client) Raw(p []byte) (byte, []byte, error) {
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(p))) //nolint:gosec // test packets
	if _, err := c.rw.Write(append(frame, p...)); err != nil {
		return 0, nil, err
	}
	var n [4]byte
	if _, err := io.ReadFull(c.rw, n[:]); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(n[:])
	if size == 0 || size > maxReply {
		return 0, nil, fmt.Errorf("sftptest: reply length %d", size)
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(c.rw, b); err != nil {
		return 0, nil, err
	}
	return b[0], b[1:], nil
}

// call sends a request of type typ with the next id and args encoded in
// order (string: SSH string; []byte: SSH string; uint32; uint64), and returns
// the reply's type and the bytes after its id. A reply to another id is an
// error.
func (c *Client) call(typ byte, args ...any) (byte, []byte, error) {
	c.id++
	p := binary.BigEndian.AppendUint32([]byte{typ}, c.id)
	for _, a := range args {
		switch v := a.(type) {
		case string:
			p = appendString(p, []byte(v))
		case []byte:
			p = appendString(p, v)
		case uint32:
			p = binary.BigEndian.AppendUint32(p, v)
		case uint64:
			p = binary.BigEndian.AppendUint64(p, v)
		default:
			return 0, nil, fmt.Errorf("sftptest: argument %T", a)
		}
	}
	rt, body, err := c.Raw(p)
	if err != nil {
		return 0, nil, err
	}
	if len(body) < 4 || binary.BigEndian.Uint32(body) != c.id {
		return 0, nil, fmt.Errorf("sftptest: reply %d to another id", rt)
	}
	return rt, body[4:], nil
}

func appendString(p, s []byte) []byte {
	p = binary.BigEndian.AppendUint32(p, uint32(len(s))) //nolint:gosec // test packets
	return append(p, s...)
}

// status is nil for STATUS OK, a *StatusError for another STATUS, else an
// error naming the reply type.
func status(typ byte, body []byte) error {
	if typ != typeStatus {
		return fmt.Errorf("sftptest: reply %d, want STATUS", typ)
	}
	code, msg := uint32(0), ""
	if len(body) >= 8 {
		code = binary.BigEndian.Uint32(body)
		if n := binary.BigEndian.Uint32(body[4:]); int(n) <= len(body)-8 {
			msg = string(body[8 : 8+n])
		}
	}
	if code == 0 {
		return nil
	}
	return &StatusError{Code: code, Msg: msg}
}

// expect turns a reply into its body when its type is want; a STATUS is its
// error.
func expect(want byte) func(byte, []byte, error) ([]byte, error) {
	return func(typ byte, body []byte, err error) ([]byte, error) {
		switch {
		case err != nil:
			return nil, err
		case typ == want:
			return body, nil
		}
		if err := status(typ, body); err != nil {
			return nil, err
		}
		return nil, errors.New("sftptest: unexpected STATUS OK")
	}
}

// do sends a request answered by STATUS.
func (c *Client) do(typ byte, args ...any) error {
	rt, body, err := c.call(typ, args...)
	if err != nil {
		return err
	}
	return status(rt, body)
}

// noAttrs is an empty attribute block.
const noAttrs = uint32(0)

// Open opens path with pflags and returns the handle.
func (c *Client) Open(path string, pflags uint32) (string, error) {
	body, err := expect(typeHandle)(c.call(typeOpen, path, pflags, noAttrs))
	if err != nil {
		return "", err
	}
	return sshString(body)
}

// Close closes handle h.
func (c *Client) Close(h string) error { return c.do(typeClose, h) }

// WriteAt writes p at off through handle h.
func (c *Client) WriteAt(h string, off uint64, p []byte) error {
	return c.do(typeWrite, h, off, p)
}

// ReadAt reads up to n bytes at off through handle h; the end of the file is
// io.EOF.
func (c *Client) ReadAt(h string, off uint64, n uint32) ([]byte, error) {
	rt, body, err := c.call(typeRead, h, off, n)
	if err == nil && rt == typeStatus {
		var se *StatusError
		if err = status(rt, body); errors.As(err, &se) && se.Code == 1 {
			return nil, io.EOF
		}
	}
	body, err = expect(typeData)(rt, body, err)
	if err != nil {
		return nil, err
	}
	s, err := sshString(body)
	return []byte(s), err
}

// Put creates or truncates path and writes data in chunks of chunk bytes.
func (c *Client) Put(path string, data []byte, chunk int) error {
	h, err := c.Open(path, FlagWrite|FlagCreat|FlagTrunc)
	if err != nil {
		return err
	}
	for off := 0; off < len(data); off += chunk {
		if err := c.WriteAt(h, uint64(off), data[off:min(off+chunk, len(data))]); err != nil {
			return err
		}
	}
	return c.Close(h)
}

// Get reads path in chunks of chunk bytes, from offset 0 to the end.
func (c *Client) Get(path string, chunk int) ([]byte, error) {
	h, err := c.Open(path, FlagRead)
	if err != nil {
		return nil, err
	}
	var out []byte
	for {
		p, err := c.ReadAt(h, uint64(len(out)), uint32(chunk)) //nolint:gosec // test sizes
		if errors.Is(err, io.EOF) {
			return out, c.Close(h)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, p...)
	}
}

// Stat stats path, following a final symlink.
func (c *Client) Stat(path string) error {
	_, err := expect(typeAttrs)(c.call(typeStat, path))
	return err
}

// Lstat stats path without following a final symlink.
func (c *Client) Lstat(path string) error {
	_, err := expect(typeAttrs)(c.call(typeLstat, path))
	return err
}

// Remove removes the file path.
func (c *Client) Remove(path string) error { return c.do(typeRemove, path) }

// Mkdir creates the directory path.
func (c *Client) Mkdir(path string) error { return c.do(typeMkdir, path, noAttrs) }

// Rename renames oldPath to newPath.
func (c *Client) Rename(oldPath, newPath string) error { return c.do(typeRename, oldPath, newPath) }

// Symlink creates link pointing at target (sent target first, as OpenSSH does).
func (c *Client) Symlink(target, link string) error { return c.do(typeSymlink, target, link) }

// Hardlink links newPath to oldPath (hardlink@openssh.com).
func (c *Client) Hardlink(oldPath, newPath string) error {
	return c.Extended("hardlink@openssh.com", oldPath, newPath)
}

// Extended sends the extension name with args (as call encodes them) and
// expects STATUS OK.
func (c *Client) Extended(name string, args ...any) error {
	return c.do(typeExtended, append([]any{name}, args...)...)
}

// Chmod sets the permissions of the file open as handle h (FSETSTAT).
func (c *Client) Chmod(h string, mode uint32) error {
	const attrPermissions = uint32(0x4)
	return c.do(typeFsetstat, h, attrPermissions, mode)
}

// sshString reads the SSH string at the start of b.
func sshString(b []byte) (string, error) {
	if len(b) < 4 || int(binary.BigEndian.Uint32(b)) > len(b)-4 {
		return "", errors.New("sftptest: short string")
	}
	return string(b[4 : 4+binary.BigEndian.Uint32(b)]), nil
}
