package mysqlconnector

import (
	"bufio"
	"io"
	"strings"

	"github.com/go-mysql-org/go-mysql/mysql"
)

// respKind is the shape of the reply to a client command.
type respKind uint8

const (
	respResult  respKind = iota // COM_QUERY, COM_STMT_EXECUTE: OK, ERR or a result set, chained by MORE_RESULTS
	respPrepare                 // COM_STMT_PREPARE: PREPARE_OK and its definitions, or ERR
	respRows                    // COM_STMT_FETCH: rows up to EOF or ERR
	respSingle                  // one packet: COM_PING, COM_INIT_DB, COM_STMT_RESET, …
	respFields                  // COM_FIELD_LIST: column definitions up to EOF or ERR
)

// respInfo is what the gateway learned of one reply.
type respInfo struct {
	Rows, Bytes     int64  // rows the client got and their payload bytes as sent
	Status          uint16 // server status of the last OK or EOF
	ErrCode         uint16 // the database's ERR as it sent it
	ErrState        string
	ErrMsg          string
	StmtID          uint32  // of a PREPARE_OK
	Params, Columns uint16  // of a PREPARE_OK; Columns also of the last result set
	Cols            []field // columns of the last result set, collected only with a row hook
	LastSeq         byte    // sequence id of the last packet the client got (before the reply: the command's)
	Truncated       bool    // a row hook cut the reply
	Whole           bool    // the reply came to its end, whether or not the client got it
}

// rowHook sees each row of a reply before the client does: p is the row
// payload (valid only during the call; a row longer than one packet never
// reaches the hook: relay cuts the reply at the bytes sent with ERR 1317
// "werbot: result truncated at <n> bytes" and tells the hook of that cut
// with p nil, its result ignored), cols the columns of its
// result set (nil for a COM_STMT_FETCH: the hook knows them
// from the execute's respInfo.Cols). It returns the row to send (p itself
// to send it unchanged; nil is malformed; valid only until the next call,
// which may reuse its memory) or stop: the row and every later
// one are dropped and the client reads stop as ERR 1317 70100. An error
// ends the relay with it; the row is not sent.
type rowHook func(p []byte, binary bool, cols []field) (out []byte, stop string, err error)

// relay copies the database's reply of kind from src to dst packet by
// packet, without assembling it, and flushes dst before every read that may
// block and at the end, so the client reads each packet as it arrives. A
// row hook makes it read rows whole; text, when not nil, rewrites the
// message of the database's ERR (respInfo keeps the original; an error of
// text ends the relay with it). An ERR whose
// message starts with "werbot:" reaches the client as "database: <message>",
// so the database cannot speak as the gateway. A LOAD DATA LOCAL request is
// not relayed (errLocalInfile); a reply that breaks the protocol the
// gateway negotiated (CLIENT_DEPRECATE_EOF, CLIENT_OPTIONAL_RESULTSET_METADATA,
// control packets larger than src's buffer) is errMalformed. Both end the
// session.
func relay(dst *bufio.Writer, src *bufio.Reader, kind respKind, binary bool, hook rowHook, text func([]byte) ([]byte, error)) (respInfo, error) {
	r := relayer{dst: dst, src: src, binary: binary, hook: hook, text: text}
	var err error
	switch kind {
	case respResult:
		err = r.results()
	case respPrepare:
		err = r.prepare()
	case respRows:
		_, err = r.rows()
	case respSingle:
		err = r.single()
	case respFields:
		err = r.fields()
	default:
		err = errMalformed
	}
	r.info.Whole = err == nil
	if ferr := dst.Flush(); err == nil {
		err = ferr
	}
	return r.info, err
}

// relayer is the state of one relay call.
type relayer struct {
	dst     *bufio.Writer
	src     *bufio.Reader
	binary  bool
	hook    rowHook
	text    func([]byte) ([]byte, error)
	info    respInfo
	started bool   // a packet was peeked: info.LastSeq is set
	cut     bool   // the hook stopped: the rest of the reply is dropped
	buf     []byte // a hooked row longer than src's buffer
}

// fill peeks n bytes of src, flushing dst first when they are not buffered.
func (r *relayer) fill(n int) ([]byte, error) {
	if r.src.Buffered() < n {
		if err := r.dst.Flush(); err != nil {
			return nil, err
		}
	}
	b, err := r.src.Peek(n)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return b, err
}

// head peeks the next packet: its payload length, sequence id and payload,
// whole when src's buffer holds it, else its first part.
func (r *relayer) head() (n int, seq byte, first []byte, err error) {
	h, err := r.fill(4)
	if err != nil {
		return 0, 0, nil, err
	}
	n, seq = packetLen(h), h[3]
	if !r.started {
		r.started, r.info.LastSeq = true, seq-1
	}
	b, err := r.fill(min(4+n, r.src.Size()))
	if err != nil {
		return 0, 0, nil, err
	}
	return n, seq, b[4:], nil
}

// emit copies the packet of payload n to the client, or drops it once the
// reply is cut.
func (r *relayer) emit(n int, seq byte) error {
	if !r.cut {
		r.info.LastSeq = seq
	}
	for left := 4 + n; left > 0; {
		if _, err := r.fill(1); err != nil {
			return err
		}
		b, _ := r.src.Peek(min(left, r.src.Buffered()))
		if !r.cut {
			if _, err := r.dst.Write(b); err != nil {
				return err
			}
		}
		_, _ = r.src.Discard(len(b))
		left -= len(b)
	}
	return nil
}

// logical emits a packet and the packets that continue its payload; it
// returns the payload bytes.
func (r *relayer) logical(n int, seq byte) (int64, error) {
	total := int64(n)
	for {
		if err := r.emit(n, seq); err != nil || n < maxPayload {
			return total, err
		}
		var err error
		if n, seq, _, err = r.head(); err != nil {
			return total, err
		}
		total += int64(n)
	}
}

// stop cuts the reply: the client reads ERR 1317 70100 msg, the rest of the
// reply is read and dropped.
func (r *relayer) stop(msg string) error {
	r.cut, r.info.Truncated = true, true
	r.info.LastSeq++
	return writeErr(r.dst, r.info.LastSeq, mysql.ER_QUERY_INTERRUPTED, "70100", msg)
}

// dbErr relays the database's ERR packet: "werbot:" messages prefixed with
// "database: ", then masked and filtered when the session masks or filters.
func (r *relayer) dbErr(n int, seq byte, first []byte) error {
	if len(first) < n {
		return errMalformed
	}
	code, state, msg, ok := parseErr(first)
	if !ok {
		return errMalformed
	}
	r.info.ErrCode, r.info.ErrState, r.info.ErrMsg = code, string(state), string(msg)
	text := r.info.ErrMsg
	if len(text) >= 7 && strings.EqualFold(text[:7], "werbot:") {
		text = "database: " + text
	}
	if r.text != nil {
		b, err := r.text([]byte(text))
		if err != nil {
			return err
		}
		text = string(b)
	}
	if r.cut || text == r.info.ErrMsg {
		return r.emit(n, seq)
	}
	r.info.LastSeq = seq
	err := writeErr(r.dst, seq, code, string(state), text)
	_, _ = r.src.Discard(4 + n)
	return err
}
