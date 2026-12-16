package mysqlconnector

import (
	"strconv"

	"github.com/go-mysql-org/go-mysql/mysql"
)

// rows relays rows up to the EOF or ERR that ends them; byErr when an ERR did.
func (r *relayer) rows() (byErr bool, err error) {
	for {
		n, seq, first, err := r.head()
		switch {
		case err != nil:
			return false, err
		case n == 0:
			return false, errMalformed
		case isEOF(n, first):
			return false, r.eof(n, seq, first)
		case first[0] == mysql.ERR_HEADER:
			return true, r.dbErr(n, seq, first)
		}
		if err := r.row(n, seq, first); err != nil {
			return false, err
		}
	}
}

// row relays one row, through the hook when there is one. A row longer
// than one packet cannot be masked or bounded, so under a hook it is never
// sent: it cuts the reply past every byte limit (Ruling T4-I1).
func (r *relayer) row(n int, seq byte, first []byte) error {
	if r.hook != nil && !r.cut {
		if n < maxPayload {
			return r.hooked(n, seq, first)
		}
		_, _, _ = r.hook(nil, r.binary, r.info.Cols) // the hook learns of the cut
		if err := r.stop("werbot: result truncated at " + strconv.FormatInt(r.info.Bytes, 10) + " bytes"); err != nil {
			return err
		}
	}
	b, err := r.logical(n, seq)
	if err == nil && !r.cut {
		r.info.Rows++
		r.info.Bytes += b
	}
	return err
}

// hooked relays a row of one packet as the hook rewrites it.
func (r *relayer) hooked(n int, seq byte, first []byte) error {
	body, left := first, 4+n
	if len(first) < n { // longer than src's buffer
		if err := r.dst.Flush(); err != nil {
			return err
		}
		_, _ = r.src.Discard(4)
		var err error
		if r.buf, err = readFull(r.src, r.buf, n); err != nil {
			return err
		}
		body, left = r.buf, 0
	}
	out, stop, err := r.hook(body, r.binary, r.info.Cols)
	switch {
	case err != nil:
		return err
	case stop != "":
		err = r.stop(stop)
	case out == nil:
		err = errMalformed
	default:
		err = writePacket(r.dst, seq, out)
		r.info.LastSeq = seq
		r.info.Rows++
		r.info.Bytes += int64(len(out))
	}
	_, _ = r.src.Discard(left)
	return err
}
