package mcpconnector

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	connmcp "github.com/werbot/werbot/internal/connector/mcp"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// errParamsCase refuses a tools/call whose params hold "name" or
// "arguments" in another case.
var errParamsCase = &RPCError{jsonrpc.CodeInvalidParams, "params name and arguments must be lowercase"}

// Keys of the _meta of a tool call that waits for an approval.
const (
	metaApprovalID  = "com.werbot/approval_id"
	metaApprovalURL = "com.werbot/approval_url"
)

// call decides a tools/call and forwards an allowed one. Invalid arguments
// are -32602; a tool the catalog does not approve, a denied call and one
// waiting for an approval are tool errors the upstream never sees. An
// approval is asked for without waiting: the client reruns the call once
// approved (Ruling C4).
func (c *session) call(w http.ResponseWriter, r *http.Request, body []byte, m *Message) {
	start := time.Now()
	op, rerr := toolOp(m.Params)
	if rerr != nil {
		writeRPCError(w, http.StatusBadRequest, m.ID, rerr)
		c.logCall(op, dbproxy.Verdict{}, start, 0, rerr.Message)
		return
	}
	if c.checked() {
		t, ok := c.lookup(r, op.Text)
		if !ok {
			msg := "werbot: tool " + op.Text + " is not available"
			writeToolError(w, m.ID, msg, nil)
			c.logCall(op, dbproxy.Verdict{}, start, 0, msg)
			return
		}
		op.Classes = t.classes
	}
	v, _ := c.g.Check(r.Context(), op) // never an error
	v = c.g.RetryApproval(r.Context(), op, v)
	if !v.Allow {
		msg, meta := refusal(v)
		writeToolError(w, m.ID, msg, meta)
		c.logCall(op, v, start, 0, msg)
		return
	}
	n, err := c.forward(w, r, body, m)
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	c.logCall(op, v, start, n, errText)
}

// toolOp is the Guard operation of a tools/call with params: the tool as
// its text, the arguments as context.args and their canonical JSON as
// Params[0], the SHA-256 of its approval text (Rulings C7, C8, C18).
// Arguments the Guard cannot read are -32602; op then carries the tool.
func toolOp(params json.RawMessage) (dbproxy.Op, *RPCError) {
	name, args, ambiguous := callParams(params)
	op := dbproxy.Op{Kind: "tool_call", Text: name}
	if ambiguous {
		return op, errParamsCase
	}
	rec, err := dbproxy.ArgsToCedar(args)
	if err != nil {
		return op, &RPCError{jsonrpc.CodeInvalidParams, err.Error()}
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	canon, err := canonical(args)
	if err != nil {
		return op, &RPCError{jsonrpc.CodeInvalidParams, "invalid arguments"}
	}
	op.Args, op.Params = rec, []string{string(canon)}
	op.SHA256 = sha256.Sum256([]byte(dbproxy.ApprovalText(op)))
	return op, nil
}

// lookup is the catalog entry of tool if it may be called; a valid name
// the catalog lacks makes the gateway list the tools first.
func (c *session) lookup(r *http.Request, name string) (tool, bool) {
	if !connmcp.ValidToolName(name) {
		return tool{}, false
	}
	if _, ok := c.tools[name]; !ok {
		c.refresh(r)
	}
	return c.available(name)
}

// refusal is the tool error of a call v refuses and its _meta: where to
// approve a call that waits for an approval, else why it is denied.
func refusal(v dbproxy.Verdict) (string, map[string]string) {
	if v.ApprovalID != "" {
		return v.Message, map[string]string{metaApprovalID: v.ApprovalID, metaApprovalURL: v.ApprovalURL}
	}
	msg := v.Message
	if msg == "" {
		msg = "access denied"
	}
	return "werbot: tool call denied: " + msg, nil
}

// refresh lists the upstream's tools into the catalog with the session
// headers of the client request r, at most maxListPages pages (Rulings G20,
// G21).
func (c *session) refresh(r *http.Request) {
	cursor := ""
	for range maxListPages {
		a, ok := c.fetchList(r, cursor)
		if !ok {
			return
		}
		c.learn(r.Context(), a.tools)
		if cursor = a.cursor(); cursor == "" {
			return
		}
	}
}

// fetchList requests one page of tools/list as "werbot-<n>" and reads its answer.
func (c *session) fetchList(r *http.Request, cursor string) (listAnswer, bool) {
	c.lists++
	type params struct {
		Cursor string `json:"cursor"`
	}
	msg := struct {
		JSONRPC string  `json:"jsonrpc"`
		ID      string  `json:"id"`
		Method  string  `json:"method"`
		Params  *params `json:"params,omitempty"`
	}{JSONRPC: "2.0", ID: "werbot-" + strconv.Itoa(c.lists), Method: "tools/list"}
	id, _ := json.Marshal(msg.ID) // a string always marshals
	if cursor != "" {
		msg.Params = &params{cursor}
	}
	body, _ := json.Marshal(msg) // always marshals
	req := ownRequest(r)
	req.Header.Set("Mcp-Method", "tools/list")
	res, err := c.send(req, body)
	if err != nil {
		return listAnswer{}, false
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return listAnswer{}, false
	}
	raw, rerr := c.listBody(req, res, id) // an agent's: upstream requests refused
	if rerr != nil {
		return listAnswer{}, false
	}
	_, a, rerr := answer(res.Header.Get("Content-Type"), raw, id, nil)
	return a, rerr == nil
}

// ownRequest is a POST of the gateway itself on the upstream session of the
// client request r: a JSON body, r's Accept, protocol version and session
// id, no other client header.
func ownRequest(r *http.Request) *http.Request {
	req := r.Clone(r.Context())
	req.Method = http.MethodPost
	req.Header = http.Header{"Content-Type": {"application/json"}}
	for _, k := range []string{"Accept", "Mcp-Protocol-Version", "Mcp-Session-Id"} {
		if v, ok := r.Header[k]; ok {
			req.Header[k] = v
		}
	}
	return req
}
