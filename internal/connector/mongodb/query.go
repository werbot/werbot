package mongodb

import (
	"bytes"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// parseQuery reads an OP_QUERY: only the handshake (hello, isMaster or
// ismaster on <db>.$cmd) is accepted; Body is its query document.
func (m *Message) parseQuery() error {
	b, err := commandNamespace(m.Raw[headerLen:])
	if err != nil {
		return err
	}
	if len(b) < 8 {
		return reject("query fields")
	}
	q, rest, err := document(b[8:], "query")
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		if _, rest, err = document(rest, "query selector"); err != nil {
			return err
		}
		if len(rest) > 0 {
			return reject("query trailing bytes")
		}
	}
	if !handshake(q) {
		return reject("query command")
	}
	m.Body = q
	return nil
}

// commandNamespace skips the flags and the <db>.$cmd namespace at the start
// of an OP_QUERY body.
func commandNamespace(b []byte) ([]byte, error) {
	if len(b) < 4 {
		return nil, reject("query flags")
	}
	i := bytes.IndexByte(b[4:], 0)
	if i < 0 {
		return nil, reject("query namespace")
	}
	if db, ok := strings.CutSuffix(string(b[4:4+i]), ".$cmd"); !ok || db == "" {
		return nil, reject("query namespace")
	}
	return b[4+i+1:], nil
}

// handshake reports whether the first key of q is a handshake command.
func handshake(q bson.Raw) bool {
	e, err := q.IndexErr(0)
	if err != nil {
		return false
	}
	switch e.Key() {
	case "hello", "isMaster", "ismaster":
		return true
	}
	return false
}
