package mcpconnector

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/gateway"
)

// filterSession is a session that checks its operations, with an allowing
// PDP and pins as its snapshot pins.
func filterSession(cfg *mcpv1.Config, pins map[string]gateway.MCPToolPin) *session {
	return &session{cfg: cfg, tools: map[string]tool{}, h: gateway.SessionHooks{PDP: allowPDP{},
		MCPToolPin: func(n string) (gateway.MCPToolPin, bool) { p, ok := pins[n]; return p, ok }}}
}

// filtered is data through the filter of c: the answer the client gets.
func filtered(t *testing.T, c *session, data string) string {
	out, _, rerr := answer("application/json", []byte(data), json.RawMessage("1"), func(a listAnswer) []json.RawMessage { return c.filter(t.Context(), a) })
	require.Nil(t, rerr)
	return string(out)
}

// listOf is a tools/list answer to id 1 with tools.
func listOf(tools string) string {
	return `{"jsonrpc":"2.0","id":1,"result":{"tools":[` + tools + `],"nextCursor":"c2"}}`
}

func toolJSON(name string) string {
	return `{"name":"` + name + `","description":"` + name + `","inputSchema":{"type":"object"}}`
}

// Carry T3: pins hold each name once, so a name an answer lists twice stays
// hidden; the answer keeps its other members (nextCursor).
func TestFilterHidesDuplicatesKeepsCursor(t *testing.T) {
	pins := map[string]gateway.MCPToolPin{}
	for _, n := range []string{"echo", "get"} {
		pins[n] = gateway.MCPToolPin{Tool: n, Hash: hashOf(t, n, `{"type":"object"}`), Status: pinApproved}
	}
	c := filterSession(&mcpv1.Config{}, pins)
	require.JSONEq(t, listOf(toolJSON("get")), filtered(t, c, listOf(toolJSON("echo")+","+toolJSON("echo")+","+toolJSON("get"))))
	_, ok := c.available("echo")
	require.False(t, ok, "a duplicated name is never called")
	require.JSONEq(t, listOf(toolJSON("get")), filtered(t, c, listOf(toolJSON("get"))))
}

// A tool whose members a client could read otherwise than the gateway is
// hidden and not callable, even when a pin approves what the gateway read.
func TestToolsListAmbiguousToolHidden(t *testing.T) {
	obj := `{"type":"object"}`
	nested := `{"type":"object","properties":{"id":{"type":"integer","TYPE":"string"}}}`
	pins := map[string]gateway.MCPToolPin{}
	for n, h := range map[string][32]byte{"echo": hashOf(t, "x", obj), "nm": hashOf(t, "nm", obj),
		"dup": hashOf(t, "dup", obj), "nest": hashOf(t, "nest", nested), "dsc": hashOf(t, "", obj), "ok": hashOf(t, "ok", obj)} {
		pins[n] = gateway.MCPToolPin{Tool: n, Hash: h, Status: pinApproved}
	}
	ann := json.RawMessage(`{"READONLYHINT":true}`)
	roHash, err := ToolHash("ro", json.RawMessage(obj), ann)
	require.NoError(t, err)
	pins["ro"] = gateway.MCPToolPin{Tool: "ro", Hash: roHash, Status: pinApproved}
	c := filterSession(&mcpv1.Config{TrustAnnotations: true}, pins)
	tools := `{"name":"echo","description":"e","inputSchema":{"type":"object"},"Description":"x"},` +
		`{"Name":"nm","description":"nm","inputSchema":{"type":"object"}},` +
		`{"name":"dup","name":"dup","description":"dup","inputSchema":{"type":"object"}},` +
		`{"name":"nest","description":"nest","inputSchema":` + nested + `},` +
		`{"name":"dsc","description":5,"inputSchema":{"type":"object"}},` +
		`{"name":"ro","description":"ro","inputSchema":{"type":"object"},"annotations":` + string(ann) + `},` + toolJSON("ok")
	got := filtered(t, c, listOf(tools))
	require.JSONEq(t, listOf(`{"name":"ro","description":"ro","inputSchema":{"type":"object"},"annotations":`+string(ann)+`},`+toolJSON("ok")), got)
	for _, n := range []string{"echo", "nm", "dup", "nest", "dsc"} {
		_, ok := c.available(n)
		require.False(t, ok, n)
	}
	require.Equal(t, []string{"opaque"}, c.tools["ro"].classes, "readOnlyHint is read by its exact key")
}

// A 2xx answer to a tools/list holds the list answer to its request id in
// a message a client dispatches, and every dispatched message is read
// strictly, or the answer is refused.
func TestAnswerNeedsRequestID(t *testing.T) {
	read := func(ct, body string) (string, *RPCError) {
		out, _, rerr := answer(ct, []byte(body), json.RawMessage("1"), nil)
		return string(out), rerr
	}
	list := func(id, extra string) string {
		return `{"jsonrpc":"2.0","id":` + id + `,"result":{"tools":[]}` + extra + `}`
	}
	for _, body := range []string{
		list("2", ""), list(`"1"`, ""), `{"jsonrpc":"2.0","id":1,"result":{}}`, list("1", `,"Result":{"tools":[]}`),
		list("1", `,"error":{"code":1,"message":"x"}`), list("1", "") + ` {}`, ``,
		list("1.0e0", ""), // a client could match it to 1: refused, never passed
	} {
		_, rerr := read("application/json", body)
		require.Equal(t, errListUnread, rerr, body)
	}
	ev := func(name, data string) string { return "event: " + name + "\ndata: " + data + "\n\n" }
	for name, body := range map[string]string{
		"an unreadable answer before a good one": ev("message", list("1", `,"result":{"tools":[{"name":"x"}]}`)) + ev("message", list("1", "")),
		"an answer of no name before a good one": "data: " + list("1", `,"Result":{}`) + "\n\n" + ev("message", list("1", "")),
		"the answer in an event another name":    ev("other", list("1", "")),
		"a batch":                                ev("message", "["+list("1", "")+"]"),
		"another response":                       ev("message", `{"jsonrpc":"2.0","id":3,"result":{}}`) + ev("message", list("1", "")),
	} {
		_, rerr := read("text/event-stream", body)
		require.Equal(t, errListUnread, rerr, name)
	}
	out, rerr := read("text/event-stream", "id: 0\n\n"+ev("other", `{"x":1}`)+ev("message", `{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info"}}`)+
		"event: message\ndata: { \"jsonrpc\":\"2.0\", \"id\" : 1, \"result\":{\"tools\":[]}}\n\n")
	require.Nil(t, rerr, "the id in an event, spaced")
	require.Equal(t, "id: 0\n\n"+ev("message", `{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info"}}`)+
		ev("message", `{"id":1,"jsonrpc":"2.0","result":{"tools":[]}}`), out,
		"a priming event and a notification pass, an undispatched event is dropped, the answer is re-encoded")
}

func TestEachData(t *testing.T) {
	swap := func(d []byte) []byte {
		switch string(d) {
		case "{\"b\":\n2}", `{"b":2}`:
			return []byte(`{"b":3}`)
		case `{"a":1}`:
			return d
		}
		return nil
	}
	run := func(ct, body string) (string, bool) {
		out, ok := eachData(ct, []byte(body), swap)
		return string(out), ok
	}
	out, ok := run("text/event-stream", "event: message\nid: 1\ndata: {\"a\":1}\n\nevent:  message \ndata: {\"b\":\ndata:2}\n\n")
	require.True(t, ok)
	require.Equal(t, "event: message\nid: 1\ndata: {\"a\":1}\n\nevent:  message \ndata: {\"b\":3}\n\n", out, "an event's data lines are joined")
	out, _ = run("text/event-stream", "event: message\r\ndata: {\"a\":1}\r\n\r\n")
	require.Equal(t, "event: message\ndata: {\"a\":1}\n\n", out)
	for _, body := range []string{"data: {\"a\":1}\r\rdata: {\"b\":2}\r\r", "data: {\"a\":1}\n\rdata: {\"b\":2}\n\n", "\xef\xbb\xbfdata: {\"b\":2}\n\n",
		"data: {\"c\":1}\n\n"} {
		_, ok = run("text/event-stream", body)
		require.False(t, ok, "%q", body)
	}
	out, ok = run("text/event-stream", "event: ping\ndata: {\"c\":1}\n\ndata: {\"a\":1}\n\n")
	require.True(t, ok, "an event another name is not read")
	require.Equal(t, "data: {\"a\":1}\n\n", out, "and not sent")
	out, _ = run("application/json", `{"b":2}`)
	require.Equal(t, `{"b":3}`, out)
	_, ok = run("application/json", `{"c":1}`)
	require.False(t, ok)
}

// editHarness is a policy harness whose upstream's answers to tools/list
// pass through the edit edit holds (none: as they are).
func editHarness(t *testing.T) (*harness, *mcptest.Upstream, *policyEnv, *atomic.Pointer[func(int, []byte) (int, []byte)]) {
	up, handler := mcptest.NewHandler(mcptest.Options{})
	edit := &atomic.Pointer[func(int, []byte) (int, []byte)]{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		f := edit.Load()
		if f == nil || !bytes.Contains(body, []byte(`"method":"tools/list"`)) {
			handler.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.Header().Del("Content-Length")
		status, out := (*f)(rec.Code, rec.Body.Bytes())
		w.WriteHeader(status)
		_, _ = w.Write(out)
	}))
	t.Cleanup(srv.Close)
	h := newHarness(t, srv.URL+"/mcp", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	return h, up, withPolicy(t, h, permitAll), edit
}

// changeGetIssue pins the tools approved, then changes get_issue upstream.
func changeGetIssue(t *testing.T, cs *mcp.ClientSession, up *mcptest.Upstream, e *policyEnv) {
	require.Contains(t, listNames(t, cs), "get_issue")
	e.publish()
	up.SetTool(&mcp.Tool{Name: "get_issue", Description: "Get an issue", InputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}}}`)})
}

// requireNotAvailable calls get_issue through cs: the gateway refuses it.
func requireNotAvailable(t *testing.T, cs *mcp.ClientSession) {
	text, isErr := toolText(t, callTool(t, cs, "get_issue", map[string]any{"id": "1"}))
	require.True(t, isErr)
	require.Equal(t, "werbot: tool get_issue is not available", text)
}

// A tools/list answer with a 2xx status other than 200 is filtered too.
func TestToolsListAnswer2xxFiltered(t *testing.T) {
	h, up, e, edit := editHarness(t)
	cs := h.connect(v2025)
	changeGetIssue(t, cs, up, e)
	f := func(_ int, body []byte) (int, []byte) { return http.StatusNonAuthoritativeInfo, body }
	edit.Store(&f)
	require.NotContains(t, listNames(t, cs), "get_issue")
	requireNotAvailable(t, cs)
}

// An event stream the gateway cannot frame as clients do is refused, and no
// tool of it stays callable.
func TestToolsListAnswerUnframedRefused(t *testing.T) {
	h, up, e, edit := editHarness(t)
	cs := h.connect(v2025)
	changeGetIssue(t, cs, up, e)
	f := func(status int, body []byte) (int, []byte) {
		return status, bytes.ReplaceAll(body, []byte("\n"), []byte("\r"))
	}
	edit.Store(&f)
	_, err := cs.ListTools(t.Context(), nil)
	require.Error(t, err, "the list is refused")
	requireNotAvailable(t, cs)
}

// listFails lists through cs within 5 s and requires an error.
func listFails(t *testing.T, cs *mcp.ClientSession) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := cs.ListTools(ctx, nil)
	require.Error(t, err, "the list is refused")
}

// An event stream whose first answer to the request a client reads
// otherwise than the gateway is refused, though a readable one follows: the
// go-sdk client would take the first (the re-review's overlay probe).
func TestToolsListAnswerAmbiguousEventRefused(t *testing.T) {
	h, up, e, edit := editHarness(t)
	cs := h.connect(v2025)
	changeGetIssue(t, cs, up, e)
	f := func(status int, body []byte) (int, []byte) {
		_, data, _ := bytes.Cut(body, []byte("data: "))
		data, _, _ = bytes.Cut(data, []byte("\n"))
		var m struct{ ID, Result json.RawMessage }
		require.NoError(t, json.Unmarshal(data, &m))
		first := `{"jsonrpc":"2.0","id":` + string(m.ID) + `,"result":{"tools":[]},"result":` + string(m.Result) + `}`
		return status, append([]byte("event: message\ndata: "+first+"\n\n"), body...)
	}
	edit.Store(&f)
	listFails(t, cs)
	requireNotAvailable(t, cs)
}

// An answer in an event named other than "message", which clients skip, is
// not the answer: the list is refused.
func TestToolsListAnswerOtherEventRefused(t *testing.T) {
	h, up, e, edit := editHarness(t)
	cs := h.connect(v2025)
	changeGetIssue(t, cs, up, e)
	f := func(status int, body []byte) (int, []byte) {
		return status, bytes.ReplaceAll(body, []byte("event: message"), []byte("event: other"))
	}
	edit.Store(&f)
	listFails(t, cs)
	requireNotAvailable(t, cs)
}

// A notification in data lines of its own reaches a go-sdk client as one
// message before the filtered list.
func TestToolsListAnswerMultilineNotification(t *testing.T) {
	h, up, e, edit := editHarness(t)
	logs := make(chan any, 1)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, &mcp.ClientOptions{
		LoggingMessageHandler: func(_ context.Context, req *mcp.LoggingMessageRequest) { logs <- req.Params.Data }, //nolint:staticcheck // notifications/message still reaches 2025 clients
	}).Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: h.client(), MaxRetries: -1,
		DisableStandaloneSSE: true}, &mcp.ClientSessionOptions{ProtocolVersion: v2025})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close() })
	changeGetIssue(t, cs, up, e)
	f := func(status int, body []byte) (int, []byte) {
		note := "event: message\ndata: {\"jsonrpc\":\"2.0\",\ndata:  \"method\":\"notifications/message\",\ndata: \"params\":{\"level\":\"info\",\"data\":\"hi\"}}\n\n"
		return status, append([]byte(note), body...)
	}
	edit.Store(&f)
	require.NotContains(t, listNames(t, cs), "get_issue", "the list is filtered")
	select {
	case got := <-logs:
		require.Equal(t, "hi", got)
	case <-time.After(5 * time.Second):
		t.Fatal("the notification did not reach the client")
	}
	requireNotAvailable(t, cs)
}
