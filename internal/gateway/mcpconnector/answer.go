package mcpconnector

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

var (
	errListTooLarge = &RPCError{jsonrpc.CodeInternalError, "werbot: tools/list answer too large"}
	errListUnread   = &RPCError{jsonrpc.CodeInternalError, "werbot: unreadable tools/list answer"}
)

// readList reads a tools/list answer body of at most MaxListBody bytes.
func readList(body io.Reader) ([]byte, *RPCError) {
	raw, err := io.ReadAll(io.LimitReader(body, MaxListBody+1))
	switch {
	case err != nil:
		return nil, errUnavailable
	case len(raw) > MaxListBody:
		return nil, errListTooLarge
	}
	return raw, nil
}

// answer reads the answer body to the tools/list request id and returns
// what the client gets: each message a client dispatches either a request
// or notification read strictly, passed compacted to one line, or a list answer
// re-encoded with the tools keep returns (nil keep: all), and the list
// answer to id. It is errListUnread when the body cannot be framed as
// clients frame it, a dispatched message is anything else, or no
// dispatched list answer has the id.
func answer(contentType string, body []byte, id json.RawMessage, keep func(listAnswer) []json.RawMessage) ([]byte, listAnswer, *RPCError) {
	var found listAnswer
	out, ok := eachData(contentType, body, func(data []byte) []byte {
		if m, err := ParseMessage(data); err == nil && m.Method != "" {
			var line bytes.Buffer
			_ = json.Compact(&line, data) // valid JSON: ParseMessage read it
			return line.Bytes()
		}
		a, ok := parseList(data)
		if !ok {
			return nil
		}
		if found.resp == nil && sameID(a.resp["id"], id) {
			found = a
		}
		if keep == nil {
			return a.with(a.raws)
		}
		return a.with(keep(a))
	})
	if !ok || found.resp == nil {
		return nil, listAnswer{}, errListUnread
	}
	return out, found, nil
}

// sameID reports whether two JSON-RPC ids are the same JSON text, spacing
// aside (a number spelled otherwise is another id: fail-closed).
func sameID(a, b json.RawMessage) bool {
	ca, err := canonical(a)
	if err != nil {
		return false
	}
	cb, err := canonical(b)
	return err == nil && bytes.Equal(ca, cb)
}

// listAnswer is a tools/list answer: the response and its result by exact
// key, the tools as sent and as read.
type listAnswer struct {
	resp, result map[string]json.RawMessage
	raws         []json.RawMessage
	tools        []listedTool
}

// parseList reads data as a tools/list answer; false when it is not one,
// its response holds a member other than jsonrpc, id and result, or its
// response or result repeats a key or holds keys equal under case folding.
func parseList(data []byte) (listAnswer, bool) {
	var a listAnswer
	var ok bool
	if a.resp, ok = members(data, false); !ok || len(a.resp) != 3 || a.resp["jsonrpc"] == nil || a.resp["id"] == nil {
		return listAnswer{}, false
	}
	if a.result, ok = members(a.resp["result"], false); !ok || json.Unmarshal(a.result["tools"], &a.raws) != nil {
		return listAnswer{}, false
	}
	a.tools = make([]listedTool, len(a.raws))
	for i, raw := range a.raws {
		a.tools[i] = readTool(raw)
	}
	return a, true
}

// cursor is the answer's nextCursor; "" when none.
func (a listAnswer) cursor() string {
	var s string
	_ = json.Unmarshal(a.result["nextCursor"], &s)
	return s
}

// with is the answer with tools in place of its tools, every other member
// kept. Its members were decoded from JSON, so they always encode.
func (a listAnswer) with(tools []json.RawMessage) []byte {
	a.result["tools"], _ = encodeJSON(tools)
	a.resp["result"], _ = encodeJSON(a.result)
	out, _ := encodeJSON(a.resp)
	return out
}

// listedTool is a tool of a tools/list answer, each member read by its exact
// key, as MCP clients read it. exact is false for a tool some client could
// read otherwise: not an object, a key repeated or equal to another under
// case folding at any depth, a description that is not a string.
type listedTool struct {
	Name, Description        string
	InputSchema, Annotations json.RawMessage
	ReadOnly                 bool // annotations.readOnlyHint
	exact                    bool
}

func readTool(raw json.RawMessage) listedTool {
	m, ok := members(raw, true)
	if !ok {
		return listedTool{}
	}
	lt := listedTool{InputSchema: m["inputSchema"], Annotations: m["annotations"]}
	_ = json.Unmarshal(m["name"], &lt.Name) // not a string: "", never a valid name
	descOK := m["description"] == nil || json.Unmarshal(m["description"], &lt.Description) == nil
	if ann, ok := members(lt.Annotations, false); ok {
		_ = json.Unmarshal(ann["readOnlyHint"], &lt.ReadOnly)
	}
	lt.exact = descOK
	return lt
}

// members reads body as one JSON object, each member's value by its exact
// key; false when it is not one or a key of the object (with deep, of any
// object in it) repeats or equals another under case folding.
func members(body []byte, deep bool) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	out := map[string]json.RawMessage{}
	err := readObject(dec, func(key string) error {
		start := dec.InputOffset()
		var err error
		if deep {
			_, err = value(dec, 1)
		} else {
			err = dec.Decode(new(json.RawMessage))
		}
		out[key] = raw(body, start, dec.InputOffset())
		return err
	})
	if err != nil {
		return nil, false
	}
	_, err = dec.Token()
	return out, errors.Is(err, io.EOF)
}

// bom is a UTF-8 byte order mark, which an event stream client drops.
var bom = []byte("\xef\xbb\xbf")

// eachData passes the JSON-RPC messages of an answer body a client
// dispatches through f, which returns the data to send or nil to refuse:
// the body itself, or the data of each event of a text/event-stream named
// "message" or nothing (as go-sdk dispatches them; the name trimmed of
// spaces). An event with another name and data is dropped; one without
// data passes as it is. ok is false when f refuses, or for an event stream
// with a line ending other than LF or CRLF or a byte order mark, which
// clients frame differently.
func eachData(contentType string, body []byte, f func(data []byte) []byte) (out []byte, ok bool) {
	if mt, _, _ := mime.ParseMediaType(contentType); mt != "text/event-stream" {
		out = f(body)
		return out, out != nil
	}
	norm := bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
	if bytes.ContainsRune(norm, '\r') || bytes.HasPrefix(norm, bom) {
		return nil, false
	}
	events := bytes.Split(norm, []byte("\n\n"))
	kept := events[:0]
	for _, ev := range events {
		ev, keep, ok := eachEvent(ev, f)
		if !ok {
			return nil, false
		}
		if keep {
			kept = append(kept, ev)
		}
	}
	return bytes.Join(kept, []byte("\n\n")), true
}

// eachEvent is one event of a stream as the client gets it: its data
// through f in one line when a client dispatches it, its other lines as
// they are; keep is false for an undispatched event with data, ok false
// when f refuses.
func eachEvent(ev []byte, f func(data []byte) []byte) (out []byte, keep, ok bool) {
	var fields, data [][]byte
	name := ""
	for line := range bytes.SplitSeq(ev, []byte("\n")) {
		if v, isData := bytes.CutPrefix(line, []byte("data:")); isData {
			data = append(data, bytes.TrimPrefix(v, []byte(" ")))
			continue
		}
		if v, isName := bytes.CutPrefix(line, []byte("event:")); isName {
			name = string(bytes.TrimSpace(v))
		}
		fields = append(fields, line)
	}
	switch {
	case data == nil:
		return ev, true, true
	case name != "" && name != "message":
		return nil, false, true
	}
	d := f(bytes.Join(data, []byte("\n")))
	if d == nil {
		return nil, false, false
	}
	return bytes.Join(append(fields, append([]byte("data: "), d...)), []byte("\n")), true, true
}
