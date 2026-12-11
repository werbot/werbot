package mcpconnector

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// FiltersOutput marks every upstream message but the answers to initialize
// and */list as passing the session's output filter (Rulings C18, G5).
func (*Connector) FiltersOutput() {}

// filters reports whether the upstream's answer to m (nil: a GET or DELETE)
// passes the session's output filter: every one under a filter but those
// to initialize and */list.
func (c *session) filters(m *Message) bool {
	return c.h.Filter != nil && (m == nil || (m.Method != "initialize" && !strings.HasSuffix(m.Method, "/list")))
}

// agentData is the response data to the agent's request m as it gets it: a
// tools/call's through agentResult, any other through the output filter
// when its answer passes it.
func (c *session) agentData(data []byte, m *Message) ([]byte, error) {
	switch {
	case m.Method == "tools/call":
		return c.agentResult(data)
	case c.filters(m):
		return c.h.Filter.JSON(data)
	}
	return data, nil
}

// filteredCopy sends the upstream's answer res to m (an agent's: a GET or
// DELETE) under the output filter (Ruling C18): an event stream event by
// event as it arrives (filteredEvents, also for an exempt answer); the rest
// of an exempt answer as it is; a JSON body whole (filteredJSON), an empty
// body as it is. A body of any other content type is refused
// (refuseAnswer) and nothing of it is sent.
func (c *session) filteredCopy(w http.ResponseWriter, res *http.Response, m *Message) (int64, error) {
	switch mt, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); {
	case mt == "text/event-stream":
		return c.filteredEvents(w, res, m)
	case !c.filters(m):
		return copyResponse(w, res), nil
	case mt == "application/json":
		return c.filteredJSON(w, res, m)
	default:
		if n, _ := io.ReadFull(res.Body, make([]byte, 1)); n > 0 {
			return 0, refuseAnswer(w, m, errors.New("werbot: response format "+mt+" cannot be masked"))
		}
	}
	writeHeader(w, res)
	return 0, nil
}

// filteredJSON sends the JSON body of res, within dbproxy.MaxFilterBuffer,
// through Filter.JSON; an empty one as it is.
func (c *session) filteredJSON(w http.ResponseWriter, res *http.Response, m *Message) (int64, error) {
	body, err := io.ReadAll(io.LimitReader(res.Body, dbproxy.MaxFilterBuffer+1))
	switch {
	case err != nil:
		return 0, refuseAnswer(w, m, err)
	case len(body) > dbproxy.MaxFilterBuffer:
		_ = c.h.Filter.Fail()
		return 0, refuseAnswer(w, m, dbproxy.ErrFilterTooLarge)
	case len(body) > 0:
		if body, err = c.h.Filter.JSON(body); err != nil {
			return 0, refuseAnswer(w, m, err)
		}
	}
	writeHeader(w, res)
	n, _ := w.Write(body)
	return int64(n), nil
}

// filteredEvents sends the event stream res, the answer to m, event by
// event as it arrives (also a long-lived GET stream): the data of each
// message (eventData) in one line, an event without data as it is, one
// with another name dropped. An event over dbproxy.MaxFilterBuffer or one
// the filter refuses fails the filter and ends the stream; nothing of it
// is sent.
func (c *session) filteredEvents(w http.ResponseWriter, res *http.Response, m *Message) (int64, error) {
	writeHeader(w, res)
	rc := http.NewResponseController(w)
	_ = rc.Flush()
	// ponytail: the bound is per event plus what bufio read ahead (≤ 4 KiB).
	lr := &io.LimitedReader{R: res.Body, N: dbproxy.MaxFilterBuffer + 1}
	var sent int64
	var ferr error
	readEvents(lr, func(ev []byte) bool {
		lr.N = dbproxy.MaxFilterBuffer + 1
		out, keep, ok := eachEvent(ev, func(data []byte) []byte { return c.eventData(m, data) })
		if !ok {
			ferr = c.h.Filter.Fail()
			return false
		}
		if keep {
			n, err := w.Write(append(out, "\n\n"...))
			sent += int64(n)
			_ = rc.Flush()
			return err == nil
		}
		return true
	})
	if lr.N <= 0 {
		_ = c.h.Filter.Fail()
		return sent, dbproxy.ErrFilterTooLarge
	}
	return sent, ferr
}

// eventData is the data of an event of the answer to m as the client gets
// it: the response to an exempt request m (initialize, */list) as it came,
// any other message (a notification, a request of the upstream) through
// Filter.JSON; nil (refused) for an error of the filter or data that is
// not JSON.
func (c *session) eventData(m *Message, data []byte) []byte {
	if !c.filters(m) {
		if msg, err := ParseMessage(data); err == nil && msg.Method == "" && sameID(msg.ID, m.ID) {
			return oneLine(data)
		}
	}
	d, err := c.h.Filter.JSON(data)
	if err != nil {
		return nil
	}
	return oneLine(d)
}

// filteredList is the tools/list answer raw of contentType to m as the
// client gets it under an output filter: the list response as it is, any
// other message of it through Filter.JSON (eventData). A message the
// filter refuses fails it.
func (c *session) filteredList(contentType string, raw []byte, m *Message) ([]byte, *RPCError) {
	if c.h.Filter == nil {
		return raw, nil
	}
	out, ok := eachData(contentType, raw, func(d []byte) []byte { return c.eventData(m, d) })
	if !ok {
		return nil, &RPCError{jsonrpc.CodeInternalError, c.h.Filter.Fail().Error()}
	}
	return out, nil
}

// oneLine is the JSON d without line breaks, as an event's one data line
// needs it (compacted only when it has one); nil when d is not JSON.
func oneLine(d []byte) []byte {
	if bytes.IndexByte(d, '\n') < 0 {
		return d
	}
	var b bytes.Buffer
	if json.Compact(&b, d) != nil {
		return nil
	}
	return b.Bytes()
}

// refuseAnswer answers the client's message m (nil: a GET or DELETE) with
// err in place of an upstream answer the filter cannot pass, and returns
// err: a tool error to a tools/call, else a 502 JSON-RPC error.
func refuseAnswer(w http.ResponseWriter, m *Message, err error) error {
	if m == nil {
		writeRPCError(w, http.StatusBadGateway, nil, &RPCError{jsonrpc.CodeInternalError, err.Error()})
		return err
	}
	agentError(w, m, http.StatusBadGateway, err)
	return err
}
