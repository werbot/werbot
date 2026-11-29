package mcpremote

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// envelope is what the guard reads of a JSON-RPC request: its raw id, its
// method and the name (params.name) or uri (params.uri) it is about.
type envelope struct {
	id        json.RawMessage
	method    string
	name, uri string
}

// rpcError is a JSON-RPC error the guard answers with 400.
type rpcError struct {
	code    int
	message string
}

var (
	errParse     = &rpcError{jsonrpc.CodeParseError, "parse error"}
	errBatch     = &rpcError{jsonrpc.CodeInvalidRequest, "batch requests are not supported"}
	errNotObject = &rpcError{jsonrpc.CodeInvalidRequest, "request must be a JSON object"}
	errNoMethod  = &rpcError{jsonrpc.CodeInvalidRequest, "method must be a non-empty string"}
	errDupKey    = &rpcError{jsonrpc.CodeInvalidParams, "duplicate key"}
)

// parseEnvelope reads body in one pass of json.Decoder.Token: one object, no
// batch, no key repeated or equal to another under case folding at the top
// level or in params, a non-empty string method.
func parseEnvelope(body []byte) (envelope, *rpcError) {
	dec := json.NewDecoder(bytes.NewReader(body))
	var e envelope
	switch t, err := dec.Token(); {
	case err != nil:
		return e, errParse
	case t == json.Delim('['):
		return e, errBatch
	case t != json.Delim('{'):
		return e, errNotObject
	}
	if rerr := readObject(dec, e.top(dec)); rerr != nil {
		return e, rerr
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return e, errParse
	}
	if e.method == "" {
		return e, errNoMethod
	}
	return e, nil
}

// top reads the fields of the request object the guard needs.
func (e *envelope) top(dec *json.Decoder) func(key string) *rpcError {
	return func(key string) *rpcError {
		switch key {
		case "id":
			if dec.Decode(&e.id) != nil {
				return errParse
			}
			return nil
		case "method":
			return stringValue(dec, &e.method, errNoMethod)
		case "params":
			t, err := dec.Token()
			if err != nil {
				return errParse
			}
			if t != json.Delim('{') {
				return skip(dec, t)
			}
			return readObject(dec, e.param(dec))
		}
		return skipValue(dec)
	}
}

// param reads name and uri of params.
func (e *envelope) param(dec *json.Decoder) func(key string) *rpcError {
	return func(key string) *rpcError {
		switch key {
		case "name":
			return stringValue(dec, &e.name, nil)
		case "uri":
			return stringValue(dec, &e.uri, nil)
		}
		return skipValue(dec)
	}
}

// readObject reads the members of an object whose '{' dec has read, each
// value by field, and its '}'; a key equal to an earlier one under case
// folding is errDupKey.
func readObject(dec *json.Decoder, field func(key string) *rpcError) *rpcError {
	seen := map[string]struct{}{}
	for dec.More() {
		t, err := dec.Token()
		key, ok := t.(string)
		if err != nil || !ok {
			return errParse
		}
		k := foldKey(key)
		if _, dup := seen[k]; dup {
			return errDupKey
		}
		seen[k] = struct{}{}
		if rerr := field(key); rerr != nil {
			return rerr
		}
	}
	if _, err := dec.Token(); err != nil {
		return errParse
	}
	return nil
}

// stringValue reads a string value into s; another JSON value is notString
// (nil: s stays empty).
func stringValue(dec *json.Decoder, s *string, notString *rpcError) *rpcError {
	t, err := dec.Token()
	if err != nil {
		return errParse
	}
	if v, ok := t.(string); ok {
		*s = v
		return nil
	}
	if rerr := skip(dec, t); rerr != nil {
		return rerr
	}
	return notString
}

// skipValue reads the next value whole.
func skipValue(dec *json.Decoder) *rpcError {
	t, err := dec.Token()
	if err != nil {
		return errParse
	}
	return skip(dec, t)
}

// skip reads the rest of the value that starts with t.
func skip(dec *json.Decoder, t json.Token) *rpcError {
	for depth := 0; ; {
		switch t {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
		if depth == 0 {
			return nil
		}
		var err error
		if t, err = dec.Token(); err != nil {
			return errParse
		}
	}
}

// foldKey maps every rune of s to the smallest rune of its case folding
// orbit: two keys fold alike exactly when strings.EqualFold holds.
func foldKey(s string) string {
	return strings.Map(func(r rune) rune {
		m := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			m = min(m, f)
		}
		return m
	}, s)
}

// checkHeaders is the legacy header check: a request of a version before
// ProtocolVersion (whose checks the go-sdk does) that sends Mcp-Method or
// Mcp-Name must send the method and the name of its body.
func checkHeaders(h http.Header, e envelope) *rpcError {
	if v := h.Get("Mcp-Protocol-Version"); v >= ProtocolVersion {
		return nil
	}
	if m, ok := h["Mcp-Method"]; ok && (len(m) != 1 || m[0] != e.method) {
		return mismatch("Mcp-Method")
	}
	if n, ok := h["Mcp-Name"]; ok && (len(n) != 1 || n[0] != e.target()) {
		return mismatch("Mcp-Name")
	}
	return nil
}

func mismatch(header string) *rpcError {
	return &rpcError{mcp.CodeHeaderMismatch, "header mismatch: " + header}
}

// target is what Mcp-Name names for the method of e.
func (e envelope) target() string {
	if e.method == "resources/read" {
		return e.uri
	}
	return e.name
}

// writeRPCError answers 400 with err for the request id (null when it is
// missing or not a string or number).
func writeRPCError(w http.ResponseWriter, id json.RawMessage, err *rpcError) {
	if len(id) == 0 || id[0] != '"' && id[0] != '-' && (id[0] < '0' || id[0] > '9') {
		id = json.RawMessage("null")
	}
	type rpcErr struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	body, _ := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   rpcErr          `json:"error"`
	}{"2.0", id, rpcErr{err.code, err.message}})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write(body)
}
