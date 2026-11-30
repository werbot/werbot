package mcpconnector

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Message is one JSON-RPC message of a client: a request (Method and ID),
// a notification (Method, no ID) or a response (ID and Result or Error).
// The raw members are the exact bytes of the body.
type Message struct {
	ID                    json.RawMessage
	Method                string
	Params, Result, Error json.RawMessage
	Notification          bool
}

// RPCError is a JSON-RPC error the gateway answers with itself.
type RPCError struct {
	Code    int
	Message string
}

func (e *RPCError) Error() string { return e.Message }

// maxDepth bounds the nesting of a message, as the go-sdk's decoder does.
const maxDepth = 1000

var (
	errParse     = &RPCError{jsonrpc.CodeParseError, "parse error"}
	errBatch     = &RPCError{jsonrpc.CodeInvalidRequest, "batch requests are not supported"}
	errNotObject = &RPCError{jsonrpc.CodeInvalidRequest, "request must be a JSON object"}
	errInvalid   = &RPCError{jsonrpc.CodeInvalidRequest, "invalid request"}
	errDupKey    = &RPCError{jsonrpc.CodeInvalidParams, "duplicate key"}
	errParams    = &RPCError{jsonrpc.CodeInvalidParams, "params must be an object"}
	errMismatch  = &RPCError{mcp.CodeHeaderMismatch, "header mismatch"}
)

// ParseMessage reads body strictly, so the gateway and the upstream read
// one message: valid UTF-8 and JSON (else -32700); one object, not a batch,
// "jsonrpc" "2.0", only the JSON-RPC members, a request, notification or
// response shape (else -32600); no key repeated or equal to another under
// case folding in any object at any depth, params an object (else -32602).
// The error is a *RPCError.
func ParseMessage(body []byte) (Message, error) {
	if !utf8.Valid(body) || !json.Valid(body) {
		return Message{}, errParse
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	switch t, _ := dec.Token(); t {
	case json.Delim('['):
		return Message{}, errBatch
	case json.Delim('{'):
	default:
		return Message{}, errNotObject
	}
	var m Message
	version := ""
	err := readObject(dec, func(key string) error {
		return m.member(dec, body, key, &version)
	})
	if err != nil {
		return Message{}, err
	}
	if version != "2.0" || !m.shaped() {
		return Message{}, errInvalid
	}
	m.Notification = m.Method != "" && m.ID == nil
	return m, nil
}

// member reads the value of the top-level member key.
func (m *Message) member(dec *json.Decoder, body []byte, key string, version *string) error {
	switch key {
	case "jsonrpc":
		return scalar(dec, func(t json.Token) bool { s, ok := t.(string); *version = s; return ok })
	case "method":
		return scalar(dec, func(t json.Token) bool { s, ok := t.(string); m.Method = s; return ok && s != "" })
	case "id":
		start := dec.InputOffset()
		err := scalar(dec, func(t json.Token) bool { _, s := t.(string); _, n := t.(json.Number); return s || n })
		m.ID = raw(body, start, dec.InputOffset())
		return err
	case "params", "result", "error":
		return m.rawMember(dec, body, key)
	}
	return errInvalid
}

// rawMember reads params (an object), result or error as their bytes.
func (m *Message) rawMember(dec *json.Decoder, body []byte, key string) error {
	start := dec.InputOffset()
	obj, err := value(dec, 1)
	if err != nil {
		return err
	}
	v := raw(body, start, dec.InputOffset())
	switch key {
	case "params":
		if !obj {
			return errParams
		}
		m.Params = v
	case "result":
		m.Result = v
	default:
		m.Error = v
	}
	return nil
}

// shaped reports whether m is a request or notification (method, no result
// or error) or a response (id and exactly one of result and error).
func (m *Message) shaped() bool {
	if m.Method != "" {
		return m.Result == nil && m.Error == nil
	}
	return m.ID != nil && m.Params == nil && (m.Result == nil) != (m.Error == nil)
}

// raw is the bytes of the value between offsets start (after the key, before
// the colon) and end.
func raw(body []byte, start, end int64) json.RawMessage {
	v := bytes.TrimLeft(body[start:end], " \t\r\n:")
	return json.RawMessage(v)
}

// scalar reads one value that must be a scalar accepted by ok.
func scalar(dec *json.Decoder, ok func(json.Token) bool) error {
	t, err := dec.Token()
	if err != nil {
		return errParse
	}
	if d, isDelim := t.(json.Delim); isDelim {
		if err := skip(dec, d, 1); err != nil {
			return err
		}
		return errInvalid
	}
	if !ok(t) {
		return errInvalid
	}
	return nil
}

// value reads one value whole, checking the keys of every object in it;
// obj reports whether it is an object.
func value(dec *json.Decoder, depth int) (obj bool, err error) {
	t, err := dec.Token()
	if err != nil {
		return false, errParse
	}
	d, isDelim := t.(json.Delim)
	if !isDelim {
		return false, nil
	}
	return d == '{', skip(dec, d, depth+1)
}

// skip reads the rest of the object or array opened by d.
func skip(dec *json.Decoder, d json.Delim, depth int) error {
	if depth > maxDepth {
		return errParse
	}
	if d == '{' {
		return readObject(dec, func(string) error { _, err := value(dec, depth); return err })
	}
	for dec.More() {
		if _, err := value(dec, depth); err != nil {
			return err
		}
	}
	_, err := dec.Token()
	return err
}

// readObject reads the members of an object whose '{' dec has read, each
// value by field, and its '}'; a key equal to an earlier one under case
// folding is errDupKey.
func readObject(dec *json.Decoder, field func(key string) error) error {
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
		if err := field(key); err != nil {
			return err
		}
	}
	_, err := dec.Token()
	return err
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

// checkHeaders compares the routing headers with the body: Mcp-Method with
// the method, Mcp-Name of a tools/call with params.name. A client of
// HeaderCheckFrom or later must send them; an older one that sends them
// must send the body's values.
func checkHeaders(h http.Header, m Message) *RPCError {
	modern := h.Get("Mcp-Protocol-Version") >= HeaderCheckFrom
	if !headerMatches(h, "Mcp-Method", m.Method, modern && m.Method != "") {
		return errMismatch
	}
	if m.Method != "tools/call" {
		return nil
	}
	name, _, _ := callParams(m.Params)
	if !headerMatches(h, "Mcp-Name", name, modern) {
		return errMismatch
	}
	return nil
}

// headerMatches reports whether header key is sent once with want, or is
// absent and not required.
func headerMatches(h http.Header, key, want string, required bool) bool {
	v, ok := h[key]
	if !ok {
		return !required
	}
	return len(v) == 1 && v[0] == want
}

// callParams are params.name ("" when it is not a string) and
// params.arguments of a tools/call, each read by its exact key; ambiguous
// reports a key equal to "name" or "arguments" only under case folding,
// which an upstream decoding keys case-insensitively would read instead.
func callParams(params json.RawMessage) (name string, args json.RawMessage, ambiguous bool) {
	var p map[string]json.RawMessage
	_ = json.Unmarshal(params, &p)
	_ = json.Unmarshal(p["name"], &name)
	for k := range p {
		if k != "name" && k != "arguments" && (strings.EqualFold(k, "name") || strings.EqualFold(k, "arguments")) {
			ambiguous = true
		}
	}
	return name, p["arguments"], ambiguous
}
