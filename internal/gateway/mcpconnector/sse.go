package mcpconnector

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

var (
	errResultTooLarge = errors.New("werbot: result too large")
	errUnreadable     = errors.New("werbot: upstream unavailable: unreadable answer")
)

// errAgentInput answers a request the upstream sends on an agent's session.
var errAgentInput = &RPCError{jsonrpc.CodeMethodNotFound, "werbot: sampling and elicitation are blocked for agents"}

// agentRead reads the answer res to the agent request id as it arrives, at
// most limit bytes, and returns the response to id compacted to one line.
// It reads the messages a client dispatches (eachEvent) strictly: a request
// of the upstream is answered errAgentInput at once (refuse) and never
// passed on, a notification is dropped. It is errResultTooLarge past limit,
// errUnreadable when the body cannot be framed as clients frame it, a
// dispatched message is not read strictly, or a response to another id
// comes first or none comes.
func (c *session) agentRead(r *http.Request, res *http.Response, id json.RawMessage, limit int64) ([]byte, error) {
	lr := &io.LimitedReader{R: res.Body, N: limit + 1}
	var found []byte
	dispatch := func(data []byte) []byte {
		m, err := ParseMessage(data)
		switch {
		case err != nil:
			return nil
		case m.Method != "":
			if !m.Notification {
				c.refuse(r, m.ID)
			}
			return data
		case !sameID(m.ID, id):
			return nil
		}
		var line bytes.Buffer
		_ = json.Compact(&line, data) // valid JSON: ParseMessage read it
		found = line.Bytes()
		return data
	}
	if mt, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); mt == "text/event-stream" {
		readEvents(lr, func(ev []byte) bool {
			_, _, ok := eachEvent(ev, dispatch)
			return ok && found == nil
		})
	} else {
		readBody(lr, dispatch)
	}
	switch {
	case found != nil:
		return found, nil
	case lr.N <= 0:
		return nil, errResultTooLarge
	}
	return nil, errUnreadable
}

// readBody passes the body lr to f when it ends within its limit.
func readBody(lr *io.LimitedReader, f func(data []byte) []byte) {
	if body, err := io.ReadAll(lr); err == nil && lr.N > 0 {
		f(body)
	}
}

// readEvents passes each event of the event stream lr to f as it arrives,
// without its line endings, until f returns false or lr ends; what follows
// the last blank line counts as one more event when lr ends within its
// limit. A byte order mark or a line ending other than LF or CRLF, which
// clients frame differently, ends it before any event (as eachData refuses
// them).
func readEvents(lr *io.LimitedReader, f func(ev []byte) bool) {
	br := bufio.NewReader(lr)
	if b, _ := br.Peek(len(bom)); bytes.Equal(b, bom) {
		return
	}
	var ev []byte
	for {
		line, err := br.ReadBytes('\n')
		line, ok := lfLine(line)
		if !ok {
			return
		}
		if string(line) == "\n" {
			if len(ev) > 0 && !f(bytes.TrimSuffix(ev, []byte("\n"))) {
				return
			}
			ev = nil
			continue
		}
		ev = append(ev, line...)
		if err != nil {
			if len(ev) > 0 && lr.N > 0 {
				f(bytes.TrimSuffix(ev, []byte("\n")))
			}
			return
		}
	}
}

// lfLine is line with a CRLF ending as LF; false when a carriage return
// stays, which clients read as another line ending.
func lfLine(line []byte) ([]byte, bool) {
	if bytes.HasSuffix(line, []byte("\r\n")) {
		line = append(line[:len(line)-2], '\n')
	}
	return line, bytes.IndexByte(line, '\r') < 0
}

// refuse answers the upstream's request id with errAgentInput on the
// upstream session of the agent request r.
func (c *session) refuse(r *http.Request, id json.RawMessage) {
	body, _ := json.Marshal(rpcError(id, errAgentInput)) // always marshals
	res, err := c.send(ownRequest(r), body)
	if err == nil {
		_ = res.Body.Close()
	}
}
