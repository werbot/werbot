package mysqlconnector

import (
	"encoding/binary"
	"math"

	"github.com/go-mysql-org/go-mysql/mysql"
)

func (r *relayer) results() error {
	for {
		more, err := r.result()
		if err != nil || !more {
			return err
		}
	}
}

// result relays one result of a respResult reply; more when another follows.
func (r *relayer) result() (more bool, err error) {
	n, seq, first, err := r.head()
	if err != nil {
		return false, err
	}
	if n == 0 || len(first) < n {
		return false, errMalformed
	}
	switch first[0] {
	case mysql.LocalInFile_HEADER:
		return false, errLocalInfile
	case mysql.OK_HEADER:
		return r.ok(n, seq, first)
	case mysql.ERR_HEADER:
		return false, r.dbErr(n, seq, first)
	}
	return r.resultSet(n, seq, first)
}

// resultSet relays a result set from its column count packet: the column
// definitions, their EOF, the rows; more when another result follows.
func (r *relayer) resultSet(n int, seq byte, first []byte) (more bool, err error) {
	cols, ok := columnCount(n, first)
	if !ok {
		return false, errMalformed
	}
	r.info.Columns = cols
	if err := r.emit(n, seq); err != nil {
		return false, err
	}
	if err := r.defs(int(cols)); err != nil {
		return false, err
	}
	if r.binary && r.info.Status&mysql.SERVER_STATUS_CURSOR_EXISTS != 0 {
		return false, nil // the rows come with COM_STMT_FETCH; a text reply has no cursor
	}
	byErr, err := r.rows()
	return !byErr && r.info.Status&mysql.SERVER_MORE_RESULTS_EXISTS != 0, err
}

// columnCount is the column count of a result set packet; a packet with
// more than the count holds the metadata flag of
// CLIENT_OPTIONAL_RESULTSET_METADATA.
func columnCount(n int, first []byte) (uint16, bool) {
	cols, w, ok := lenenc(first)
	if !ok || w != n || cols == 0 || cols > math.MaxUint16 {
		return 0, false
	}
	return uint16(cols), true
}

// ok relays an OK packet; more when another result follows.
func (r *relayer) ok(n int, seq byte, first []byte) (more bool, err error) {
	st, ok := okStatus(first)
	if !ok {
		return false, errMalformed
	}
	r.info.Status = st
	return st&mysql.SERVER_MORE_RESULTS_EXISTS != 0, r.emit(n, seq)
}

// defs relays count column (or parameter) definitions and the EOF that must
// follow them; with a row hook it collects their types.
func (r *relayer) defs(count int) error {
	if r.hook != nil {
		r.info.Types = r.info.Types[:0]
	}
	for range count {
		if err := r.def(); err != nil {
			return err
		}
	}
	n, seq, first, err := r.head()
	if err != nil {
		return err
	}
	if !isEOF(n, first) {
		return errMalformed // CLIENT_DEPRECATE_EOF drops this EOF
	}
	return r.eof(n, seq, first)
}

// def relays one definition, its type collected for a row hook.
func (r *relayer) def() error {
	n, seq, first, err := r.head()
	if err != nil {
		return err
	}
	if n == 0 || len(first) < n || first[0] == mysql.EOF_HEADER || first[0] == mysql.ERR_HEADER {
		return errMalformed
	}
	if r.hook != nil {
		t, ok := columnType(first)
		if !ok {
			return errMalformed
		}
		r.info.Types = append(r.info.Types, t)
	}
	return r.emit(n, seq)
}

// isEOF reports whether the packet is an EOF (or, where rows may follow, a
// row cannot be one: a row starting 0xfe is 9 bytes at least).
func isEOF(n int, first []byte) bool { return n > 0 && n < 9 && first[0] == mysql.EOF_HEADER }

// eof relays an EOF packet; one of another length is the OK terminator of
// CLIENT_DEPRECATE_EOF.
func (r *relayer) eof(n int, seq byte, first []byte) error {
	if n != 5 {
		return errMalformed
	}
	r.info.Status = binary.LittleEndian.Uint16(first[3:5])
	return r.emit(n, seq)
}

// single relays a reply of one packet.
func (r *relayer) single() error {
	n, seq, first, err := r.head()
	if err != nil {
		return err
	}
	if n > 0 {
		switch first[0] {
		case mysql.LocalInFile_HEADER:
			return errLocalInfile
		case mysql.ERR_HEADER:
			return r.dbErr(n, seq, first)
		case mysql.OK_HEADER:
			_, err = r.ok(n, seq, first)
			return err
		}
	}
	_, err = r.logical(n, seq)
	return err
}

// fields relays the column definitions of a COM_FIELD_LIST up to EOF or ERR.
func (r *relayer) fields() error {
	for {
		n, seq, first, err := r.head()
		switch {
		case err != nil:
			return err
		case n == 0 || len(first) < n:
			return errMalformed
		case isEOF(n, first):
			return r.eof(n, seq, first)
		case first[0] == mysql.ERR_HEADER:
			return r.dbErr(n, seq, first)
		}
		if err := r.emit(n, seq); err != nil {
			return err
		}
	}
}

// prepare relays a PREPARE_OK and its parameter and column definitions, or
// an ERR. A PREPARE_OK of 13 bytes carries the metadata flag of
// CLIENT_OPTIONAL_RESULTSET_METADATA.
func (r *relayer) prepare() error {
	n, seq, first, err := r.head()
	if err != nil {
		return err
	}
	if n > 0 && first[0] == mysql.ERR_HEADER {
		return r.dbErr(n, seq, first)
	}
	if !r.prepareOK(n, first) {
		return errMalformed
	}
	if err := r.emit(n, seq); err != nil {
		return err
	}
	if r.info.Params > 0 {
		if err := r.defs(int(r.info.Params)); err != nil {
			return err
		}
	}
	if r.info.Columns > 0 {
		return r.defs(int(r.info.Columns))
	}
	return nil
}

// prepareOK reads the statement id and the counts of a PREPARE_OK; false
// for any other packet.
func (r *relayer) prepareOK(n int, first []byte) bool {
	if n < 9 || n > 12 || first[0] != mysql.OK_HEADER {
		return false
	}
	r.info.StmtID = binary.LittleEndian.Uint32(first[1:5])
	r.info.Columns = binary.LittleEndian.Uint16(first[5:7])
	r.info.Params = binary.LittleEndian.Uint16(first[7:9])
	return true
}
