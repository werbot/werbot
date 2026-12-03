package mcpremote

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rpcCode is the error code and id of a 400 JSON-RPC answer.
func rpcCode(t *testing.T, res reply) (code float64, id any) {
	t.Helper()
	require.Equal(t, http.StatusBadRequest, res.StatusCode)
	m := rpc(t, res)
	e, ok := m["error"].(map[string]any)
	require.True(t, ok, "%v", m)
	return e["code"].(float64), m["id"]
}

// Duplicate keys, keys equal under case folding (top level and params),
// batches and invalid JSON are refused before the go-sdk; a body over
// MaxBody is 413. No tool runs.
func TestStrictEnvelope(t *testing.T) {
	s := newStand(t, nil)
	params := `"params":{"name":"run_status","arguments":{}}`
	for body, want := range map[string]float64{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"run_status","name":"ssh_exec"}}`: jsonrpc.CodeInvalidParams,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"Name":"x","name":"run_status"}}`:        jsonrpc.CodeInvalidParams,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","Method":"tools/list",` + params + `}`:             jsonrpc.CodeInvalidParams,
		`{"jsonrpc":"2.0","id":1,"id":2,"method":"tools/call",` + params + `}`:                            jsonrpc.CodeInvalidParams,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"ſ":1,"S":2}}`:                           jsonrpc.CodeInvalidParams,
		`[{"jsonrpc":"2.0","id":1,"method":"tools/call",` + params + `}]`:                                 jsonrpc.CodeInvalidRequest,
		`"tools/call"`:                        jsonrpc.CodeInvalidRequest,
		`{"jsonrpc":"2.0","id":1,"method":7}`: jsonrpc.CodeInvalidRequest,
		`{"jsonrpc":"2.0","id":1}`:            jsonrpc.CodeInvalidRequest,
		`{`:                                   jsonrpc.CodeParseError,
		`{"jsonrpc":"2.0","id":1,"method":"ping"} {}`:      jsonrpc.CodeParseError,
		`{"jsonrpc":"2.0","id":1,"method":"ping"`:          jsonrpc.CodeParseError,
		`{"jsonrpc":"2.0","id":1,"method":"ping","x":[1,}`: jsonrpc.CodeParseError,
	} {
		code, _ := rpcCode(t, s.do(t, call{body: body, header: map[string]string{"Mcp-Protocol-Version": "2025-11-25"}}))
		assert.Equal(t, want, code, body)
	}
	big := `{"jsonrpc":"2.0","id":1,"method":"ping","x":"` + strings.Repeat("a", MaxBody) + `"}`
	assert.Equal(t, http.StatusRequestEntityTooLarge, s.do(t, call{body: big}).StatusCode)
	assert.Empty(t, s.runs.seen())

	g, ran := guardOnly(s)
	for body, want := range map[string]int{big: http.StatusRequestEntityTooLarge, `{"method":"ping","Method":"ping"}`: http.StatusBadRequest} {
		for _, length := range []int64{int64(len(body)), -1} { // declared, and chunked
			rec, req := httptest.NewRecorder(), guardRequest(body)
			req.ContentLength = length
			g.ServeHTTP(rec, req)
			assert.Equal(t, want, rec.Code, length)
		}
	}
	assert.False(t, ran.Load(), "the go-sdk never sees a refused body")
}

// TestSDKSeesCheckedBytes: the go-sdk reads exactly the bytes the envelope
// was checked on.
func TestSDKSeesCheckedBytes(t *testing.T) {
	var seen []byte
	sdk := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen, _ = io.ReadAll(r.Body) })
	cfg := Config{PublicURL: publicURL, Allow: func(context.Context, string, int, time.Duration) (bool, error) { return true, nil }}
	body := " " + legacyCall(5).body + "\n"
	newGuard(cfg, newStand(t, nil).verify, sdk).ServeHTTP(httptest.NewRecorder(), guardRequest(body))
	assert.Equal(t, body, string(seen))
}

// guardOnly is the guard of s in front of a stand-in for the go-sdk that
// records whether it ran.
func guardOnly(s *stand) (*guard, *atomic.Bool) {
	var ran atomic.Bool
	sdk := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { ran.Store(true) })
	cfg := Config{PublicURL: publicURL, WebURL: webURL, Allow: func(context.Context, string, int, time.Duration) (bool, error) { return true, nil }}
	return newGuard(cfg, s.verify, sdk), &ran
}

// guardRequest is a POST of body with rawGood.
func guardRequest(body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+rawGood)
	return r
}

// On 2026-07-28 the go-sdk refuses a header that does not match the body
// with -32020 and the body's id; a 2025-11-25 request without Mcp-* headers
// passes. No tool runs on a 400.
func TestHeaderBodyMismatch(t *testing.T) {
	s := newStand(t, nil)
	edits := map[string]func(c *call){
		"name":         func(c *call) { c.header["Mcp-Name"] = "ssh_exec" },
		"no method":    func(c *call) { c.header["Mcp-Method"] = "" },
		"other method": func(c *call) { c.header["Mcp-Method"] = "tools/list" },
		"meta version": func(c *call) { c.body = strings.Replace(c.body, `"`+ProtocolVersion+`"`, `"2025-11-25"`, 1) },
	}
	for name, edit := range edits {
		c := newCall(42, "run_status", map[string]any{})
		edit(&c)
		code, id := rpcCode(t, s.do(t, c))
		assert.InDelta(t, mcp.CodeHeaderMismatch, code, 0, name)
		assert.InDelta(t, 42, id, 0, name)
	}
	assert.Empty(t, s.runs.seen())
	assert.Equal(t, http.StatusOK, s.do(t, legacyCall(1)).StatusCode)
	assert.Len(t, s.runs.seen(), 1)
}

// A request of an older version that sends Mcp-Method or Mcp-Name must send
// its body's method and name (uri for resources/read), else -32020.
func TestLegacyHeadersPresentMustMatch(t *testing.T) {
	s := newStand(t, nil)
	for _, h := range []map[string]string{
		{"Mcp-Method": "tools/list"},
		{"Mcp-Name": "ssh_exec"},
		{"Mcp-Method": "tools/call", "Mcp-Name": "db_query"},
		{"Mcp-Protocol-Version": "", "Mcp-Method": "ping"},
	} {
		c := legacyCall(3)
		for k, v := range h {
			c.header[k] = v
		}
		code, id := rpcCode(t, s.do(t, c))
		assert.InDelta(t, mcp.CodeHeaderMismatch, code, 0, "%v", h)
		assert.InDelta(t, 3, id, 0, "%v", h)
	}
	assert.Empty(t, s.runs.seen())

	c := legacyCall(4)
	c.header["Mcp-Method"], c.header["Mcp-Name"] = "tools/call", "run_status"
	assert.Equal(t, http.StatusOK, s.do(t, c).StatusCode)

	e := envelope{method: "resources/read", uri: "werbot://x", name: "n"}
	assert.Nil(t, checkHeaders(http.Header{"Mcp-Name": {"werbot://x"}}, e))
	assert.NotNil(t, checkHeaders(http.Header{"Mcp-Name": {"n"}}, e))
	assert.NotNil(t, checkHeaders(http.Header{"Mcp-Method": {"resources/read", "resources/read"}}, e), "two values")
}

// objectKeys are the keys of the JSON object raw, in order.
func objectKeys(t *testing.T, raw []byte) []string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil
	}
	var keys []string
	for dec.More() {
		k, err := dec.Token()
		require.NoError(t, err)
		keys = append(keys, k.(string))
		var v json.RawMessage
		require.NoError(t, dec.Decode(&v))
	}
	return keys
}

// noFoldDuplicates fails when two keys are equal under case folding.
func noFoldDuplicates(t *testing.T, keys []string) {
	for i := range keys {
		for j := range i {
			if strings.EqualFold(keys[i], keys[j]) {
				t.Fatalf("keys %q and %q fold alike", keys[i], keys[j])
			}
		}
	}
}

// parseEnvelope never panics; what it accepts is one JSON object with a
// method and no keys equal under case folding at the top level or in
// params.
func FuzzMCPJSONRPC(f *testing.F) {
	f.Add([]byte(newCall(1, "ssh_exec", map[string]any{"resource": "web1", "command": "id"}).body))
	f.Add([]byte(legacyCall(2).body))
	f.Add([]byte(`{"jsonrpc":"2.0","id":"a","method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`))
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`))
	f.Add([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	f.Add([]byte(`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`))
	f.Add([]byte(`{"method":"a","Method":"b","params":{"K":1,"k":2}}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		e, rerr := parseEnvelope(body)
		if rerr != nil {
			return
		}
		if !json.Valid(body) {
			t.Fatal("accepted invalid JSON")
		}
		keys := objectKeys(t, body)
		if keys == nil || e.method == "" {
			t.Fatal("accepted a body that is no object with a method")
		}
		noFoldDuplicates(t, keys)
		var top map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &top))
		if p, ok := top["params"]; ok {
			noFoldDuplicates(t, objectKeys(t, p))
		}
		sdkSeesTheSame(t, body, e)
	})
}

// sdkSeesTheSame fails when the go-sdk decodes body as a request of another
// method, or a tools/call of another name, than the envelope e.
func sdkSeesTheSame(t *testing.T, body []byte, e envelope) {
	m, err := jsonrpc.DecodeMessage(body)
	r, ok := m.(*jsonrpc.Request)
	if err != nil || !ok {
		return
	}
	if r.Method != e.method {
		t.Fatalf("the go-sdk sees method %q, the guard %q", r.Method, e.method)
	}
	var params map[string]json.RawMessage // keys match exactly, as in the go-sdk's decoder
	var name string
	if r.Method == "tools/call" && json.Unmarshal(r.Params, &params) == nil && json.Unmarshal(params["name"], &name) == nil && name != e.name {
		t.Fatalf("the go-sdk sees tool %q, the guard %q", name, e.name)
	}
}
