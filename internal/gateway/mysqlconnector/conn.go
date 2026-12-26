package mysqlconnector

import (
	"bufio"
	"errors"
	"io"
	"net"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
)

// bufSize is the buffer of each side's reader and writer.
const bufSize = 64 << 10

var errNoRow = errors.New("mysql: no row")

// streamConn is a session stream as the net.Conn go-mysql's server needs:
// it reads, writes and closes; the addresses only fill its messages and
// deadlines are not supported (the handshake timer closes the stream).
type streamConn struct{ io.ReadWriteCloser }

func (streamConn) LocalAddr() net.Addr              { return streamAddr{} }
func (streamConn) RemoteAddr() net.Addr             { return streamAddr{} }
func (streamConn) SetDeadline(time.Time) error      { return nil }
func (streamConn) SetReadDeadline(time.Time) error  { return nil }
func (streamConn) SetWriteDeadline(time.Time) error { return nil }

type streamAddr struct{}

func (streamAddr) Network() string { return "werbot" }
func (streamAddr) String() string  { return "werbot" }

// dbSide is the database end of a session: the login's connection and the
// buffered reader and writer over its stream that every exchange after the
// login uses (the login leaves go-mysql's own buffer empty: the database
// sends nothing unasked).
type dbSide struct {
	*client.Conn
	nc net.Conn // the stream under r and w
	r  *bufio.Reader
	w  *bufio.Writer
}

func newDBSide(c *client.Conn) *dbSide {
	nc := c.Conn.Conn
	return &dbSide{Conn: c, nc: nc, r: bufio.NewReaderSize(nc, bufSize), w: bufio.NewWriterSize(nc, bufSize)}
}

// query sends text as the gateway's own COM_QUERY and reads the whole reply
// without relaying it; hook, when set, sees its rows. A database ERR is a
// *mysql.MyError.
func (d *dbSide) query(text string, hook rowHook) error {
	if err := writePacket(d.w, 0, append([]byte{mysql.COM_QUERY}, text...)); err != nil {
		return err
	}
	if err := d.w.Flush(); err != nil {
		return err
	}
	info, err := relay(bufio.NewWriterSize(io.Discard, 16), d.r, respResult, false, hook, nil)
	if err == nil && info.ErrCode != 0 {
		err = &mysql.MyError{Code: info.ErrCode, State: info.ErrState, Message: info.ErrMsg}
	}
	return err
}

// row is the non-NULL values of the first row text answers, in order.
func (d *dbSide) row(text string) ([]string, error) {
	var row []string
	var got, bad bool
	err := d.query(text, func(p []byte, _ bool, _ []field) ([]byte, string, error) {
		if !got {
			got = true
			_, merr := maskTextRow(nil, p, func(_ int, v []byte) ([]byte, bool, error) { row = append(row, string(v)); return v, false, nil })
			bad = merr != nil
		}
		return p, "", nil
	})
	switch {
	case err != nil:
		return nil, err
	case bad:
		return nil, errMalformed
	case !got:
		return nil, errNoRow
	}
	return row, nil
}
