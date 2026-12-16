package mcpconnector

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// agentMethods are the methods an agent may send: the tools methods and
// what a session needs to reach them.
var agentMethods = map[string]bool{
	"initialize": true, "server/discover": true, "ping": true, "tools/list": true, "tools/call": true,
	"notifications/initialized": true, "notifications/cancelled": true,
}

var errAgentMethod = &RPCError{jsonrpc.CodeMethodNotFound, "werbot: method not allowed for agents"}

// errInputRequired is the tool error of a result that asks an agent for input.
const errInputRequired = "werbot: input requests are blocked for agents"

// blockedCaps are the client capabilities an upstream never sees from an
// agent: they would let it ask the agent's client for input.
var blockedCaps = []string{"sampling", "elicitation", "roots"}

// admit lets an agent send only agentMethods, answering any other message
// errAgentMethod (200 to a request, 400 to a notification or response), and
// strips the blocked capabilities of its message (stripClientCaps). A
// person's message passes as it is.
func (c *session) admit(w http.ResponseWriter, body []byte, m *Message) ([]byte, bool) {
	if !c.agent {
		return body, true
	}
	if !agentMethods[m.Method] {
		status := http.StatusBadRequest
		if m.Method != "" && !m.Notification {
			status = http.StatusOK
		}
		writeRPCError(w, status, m.ID, errAgentMethod)
		return nil, false
	}
	return stripClientCaps(body, m), true
}

// stripClientCaps is the message body m without the blockedCaps in
// initialize's params.capabilities and in params._meta's client
// capabilities, each key matched under case folding as an upstream may
// decode it; body itself when none is there. m.Params follows.
func stripClientCaps(body []byte, m *Message) []byte {
	params, ok := members(m.Params, false)
	if !ok {
		return body
	}
	changed := m.Method == "initialize" && stripCaps(params, "capabilities")
	for _, k := range foldedKeys(params, "_meta") {
		if meta, ok := members(params[k], false); ok && stripCaps(meta, mcp.MetaKeyClientCapabilities) {
			params[k], _ = encodeJSON(meta) // decoded members always encode
			changed = true
		}
	}
	if !changed {
		return body
	}
	msg, _ := members(body, false) // ParseMessage read it
	msg["params"], _ = encodeJSON(params)
	out, _ := encodeJSON(msg)
	m.Params = msg["params"]
	return out
}

// stripCaps removes the blockedCaps from each object obj holds under key;
// it reports whether one was there.
func stripCaps(obj map[string]json.RawMessage, key string) bool {
	changed := false
	for _, k := range foldedKeys(obj, key) {
		caps, ok := members(obj[k], false)
		if !ok {
			continue
		}
		n := len(caps)
		for _, b := range blockedCaps {
			for _, ck := range foldedKeys(caps, b) {
				delete(caps, ck)
			}
		}
		if len(caps) < n {
			obj[k], _ = encodeJSON(caps) // decoded members always encode
			changed = true
		}
	}
	return changed
}

// foldedKeys are the keys of obj equal to key under case folding.
func foldedKeys(obj map[string]json.RawMessage, key string) []string {
	var out []string
	for k := range obj {
		if strings.EqualFold(k, key) {
			out = append(out, k)
		}
	}
	return out
}

// relay sends the client the upstream's answer res to m: an agent's POST
// answer through agentAnswer, any other under an output filter through
// filteredCopy, else as it arrives.
func (c *session) relay(w http.ResponseWriter, r *http.Request, res *http.Response, m *Message) (int64, error) {
	switch {
	case c.agent && m != nil:
		return c.agentAnswer(w, r, res, m)
	case c.h.Filter != nil:
		return c.filteredCopy(w, res, m)
	}
	return copyResponse(w, res), nil
}

// agentAnswer sends an agent the answer res to its message m: to a
// notification only the status and headers; to a request only the response
// to it, as one JSON message (agentRead) through agentData. A 404 to a request with Mcp-Session-Id (the upstream lost
// the session) reaches it bare, with no body; another status other than 2xx, an unread or too large answer
// answer m with agentError.
func (c *session) agentAnswer(w http.ResponseWriter, r *http.Request, res *http.Response, m *Message) (int64, error) {
	if m.Notification {
		writeHeader(w, res)
		return 0, nil
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		err := errors.New("werbot: upstream unavailable: " + res.Status)
		if res.StatusCode == http.StatusNotFound && r.Header.Get("Mcp-Session-Id") != "" { // a lost session: the client must see it to start a new one
			writeHeader(w, res)
		} else {
			agentError(w, m, res.StatusCode, err)
		}
		return 0, err
	}
	limit, call := int64(MaxListBody), m.Method == "tools/call"
	if call {
		limit = AgentReadMax
	}
	data, err := c.agentRead(r, res, m.ID, limit)
	if err != nil {
		agentError(w, m, http.StatusBadGateway, err)
		return 0, err
	}
	if data, err = c.agentData(data, m); err != nil {
		agentError(w, m, http.StatusBadGateway, err)
		return 0, err
	}
	res.Header.Set("Content-Type", "application/json")
	writeHeader(w, res)
	n, _ := w.Write(data)
	return int64(n), nil
}

// agentError answers the agent's request m with err: a tool error to a
// tools/call, else a JSON-RPC error with status.
func agentError(w http.ResponseWriter, m *Message, status int, err error) {
	if m.Method == "tools/call" {
		writeToolError(w, m.ID, err.Error(), nil)
		return
	}
	writeRPCError(w, status, m.ID, &RPCError{jsonrpc.CodeInternalError, err.Error()})
}

// listBody reads the tools/list answer res to id: a person's whole
// (readList), an agent's response alone (agentRead), then sent as JSON.
func (c *session) listBody(r *http.Request, res *http.Response, id json.RawMessage) ([]byte, *RPCError) {
	if !c.agent {
		return readList(res.Body)
	}
	data, err := c.agentRead(r, res, id, MaxListBody)
	switch {
	case errors.Is(err, errResultTooLarge):
		return nil, errListTooLarge
	case err != nil:
		return nil, errListUnread
	}
	res.Header.Set("Content-Type", "application/json")
	return data, nil
}
