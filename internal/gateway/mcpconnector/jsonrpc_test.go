package mcpconnector

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseMessage(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":"a-1","method":"tools/call","params": {"name":"echo", "arguments":{"q":[1, 2.50]}}}`)
	m, err := ParseMessage(body)
	require.NoError(t, err)
	require.Equal(t, `"a-1"`, string(m.ID))
	require.Equal(t, "tools/call", m.Method)
	require.Equal(t, `{"name":"echo", "arguments":{"q":[1, 2.50]}}`, string(m.Params), "params are the exact bytes")
	require.False(t, m.Notification)

	m, err = ParseMessage([]byte(` {"method":"notifications/initialized","jsonrpc":"2.0"} `))
	require.NoError(t, err)
	require.True(t, m.Notification)
	require.Nil(t, m.ID)

	m, err = ParseMessage([]byte(`{"jsonrpc":"2.0","id":3,"result":{"content":[]}}`))
	require.NoError(t, err)
	require.Equal(t, "3", string(m.ID))
	require.Equal(t, `{"content":[]}`, string(m.Result))

	m, err = ParseMessage([]byte(`{"jsonrpc":"2.0","id":3,"error":{"code":-32601,"message":"no"}}`))
	require.NoError(t, err)
	require.Equal(t, `{"code":-32601,"message":"no"}`, string(m.Error))

	for body, code := range map[string]int{
		`{"jsonrpc":"2.0","id":3,"result":{},"error":{}}`:       -32600,
		`{"jsonrpc":"2.0","result":{}}`:                         -32600,
		`{"jsonrpc":"2.0","id":3,"method":"ping","result":{}}`:  -32600,
		`{"jsonrpc":"2.0","id":3,"params":{},"result":{}}`:      -32600,
		`{"jsonrpc":"2.0","id":null,"method":"ping"}`:           -32600,
		`{"jsonrpc":"2.0","id":{},"method":"ping"}`:             -32600,
		`{"jsonrpc":"2.0","id":1,"method":""}`:                  -32600,
		`{"jsonrpc":"2.0","id":1,"method":7}`:                   -32600,
		`{"jsonrpc":2,"id":1,"method":"ping"}`:                  -32600,
		`{"jsonrpc":"2.0","id":1}`:                              -32600,
		`"ping"`:                                                -32600,
		`{"jsonrpc":"2.0","id":1,"method":"ping","params":[1]}`: -32602,
		`{"jsonrpc":"2.0","id":1,"method":"ping","params":"x"}`: -32602,
		`{"jsonrpc":"2.0","id":1,"method":"ping"} {}`:           -32700,
		``: -32700,
		`{"jsonrpc":"2.0","id":1,"method":"ping","params":{"a":{"b":1},"a":2}}`:                                                 -32602,
		`{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":` + strings.Repeat("[", 1001) + strings.Repeat("]", 1001) + `}}`: -32700,
	} {
		_, err := ParseMessage([]byte(body))
		rerr, ok := errors.AsType[*RPCError](err)
		require.True(t, ok, "%s: %v", body, err)
		require.Equal(t, code, rerr.Code, body)
	}
}

func TestCheckHeaders(t *testing.T) {
	call, err := ParseMessage([]byte(callBody("echo", `{}`)))
	require.NoError(t, err)
	resp, err := ParseMessage([]byte(`{"jsonrpc":"2.0","id":3,"result":{}}`))
	require.NoError(t, err)
	for _, tc := range []struct {
		hdr  map[string]string
		m    Message
		fail bool
	}{
		{map[string]string{}, call, false},
		{map[string]string{"Mcp-Protocol-Version": v2026, "Mcp-Method": "tools/call", "Mcp-Name": "echo"}, call, false},
		{map[string]string{"Mcp-Protocol-Version": v2026, "Mcp-Method": "tools/call"}, call, true},
		{map[string]string{"Mcp-Protocol-Version": "2027-01-01", "Mcp-Name": "echo"}, call, true},
		{map[string]string{"Mcp-Method": "tools/call", "Mcp-Name": "Echo"}, call, true},
		{map[string]string{"Mcp-Protocol-Version": v2026}, resp, false},
		{map[string]string{"Mcp-Method": "tools/call"}, resp, true},
	} {
		h := http.Header{}
		for k, v := range tc.hdr {
			h.Set(k, v)
		}
		require.Equal(t, tc.fail, checkHeaders(h, tc.m) != nil, "%v", tc.hdr)
	}
	twice := http.Header{"Mcp-Method": {"tools/call", "tools/call"}}
	require.NotNil(t, checkHeaders(twice, call), "a header sent twice")
}

func TestToolHashCanonical(t *testing.T) {
	a := json.RawMessage(`{"type":"object","properties":{"b":{"type":"string"},"a":{"type":"integer","maximum":1e3}}}`)
	b := json.RawMessage(` { "properties" : { "a" : { "maximum" : 1e3 , "type" : "integer" } , "b":{"type":"string"} } , "type" : "object" } `)
	ha, err := ToolHash("Get an issue", a, nil)
	require.NoError(t, err)
	hb, err := ToolHash("Get an issue", b, nil)
	require.NoError(t, err)
	require.Equal(t, ha, hb, "key order and spacing never change the hash")

	other, err := ToolHash("Get an issue!", a, nil)
	require.NoError(t, err)
	require.NotEqual(t, ha, other)

	withAnn, err := ToolHash("Get an issue", a, json.RawMessage(`{"readOnlyHint":true}`))
	require.NoError(t, err)
	empty, err := ToolHash("Get an issue", a, json.RawMessage(`{}`))
	require.NoError(t, err)
	require.NotEqual(t, ha, withAnn)
	require.NotEqual(t, withAnn, empty)

	got, err := ToolHash("d", json.RawMessage(`{"b":"<&>","a":1.50}`), nil)
	require.NoError(t, err)
	require.Equal(t, sha256.Sum256([]byte("d\x00{\"a\":1.50,\"b\":\"<&>\"}")), got, "numbers as text, no HTML escaping")

	_, err = ToolHash("d", json.RawMessage(`{"a":1}{}`), nil)
	require.Error(t, err)
	_, err = ToolHash("d", nil, nil)
	require.Error(t, err)
	for _, bad := range []string{`{"a":1,"a":2}`, `{"p":{"x":{"y":1,"y":2}}}`, `{"a":[{"b":1,"b":1}]}`, "{\"a\":\"\xff\"}"} {
		_, err = ToolHash("d", json.RawMessage(bad), nil)
		require.ErrorIs(t, err, errSchema, bad)
		_, err = ToolHash("d", a, json.RawMessage(bad))
		require.ErrorIs(t, err, errSchema, "annotations %s", bad)
	}
	ci, err := ToolHash("d", json.RawMessage(`{"id":1,"ID":2,"e":[]}`), nil)
	require.NoError(t, err, "keys that differ only in case are distinct schema properties")
	require.Equal(t, sha256.Sum256([]byte("d\x00{\"ID\":2,\"e\":[],\"id\":1}")), ci)
}

// toolCall1K is a tools/call with 1 KiB of arguments.
var toolCall1K = []byte(callBody("echo", `{"q":"`+strings.Repeat("x", 900)+`","n":[1,2,3],"o":{"a":true,"b":null,"c":"d"}}`))

func BenchmarkParseMessage(b *testing.B) {
	b.ReportAllocs()
	b.SetBytes(int64(len(toolCall1K)))
	for b.Loop() {
		if _, err := ParseMessage(toolCall1K); err != nil {
			b.Fatal(err)
		}
	}
}
