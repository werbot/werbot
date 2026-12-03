package mcpconnector

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
)

func FuzzMCPJSONRPC(f *testing.F) {
	for _, seed := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		callBody("echo", `{"q":"x","n":[1,2.5,-3e2],"o":{"a":null}}`),
		callBody("echo", `{"a":1,"a":2}`),
		callBody("echo", `{"a":{"b":{"c":{"d":[{"e":1,"E":2}]}}}}`),
		`{"jsonrpc":"2.0","id":"x","result":{"content":[]}}`,
		`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","params":{"K":1,"k":2}}`,
		"{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"p\xffing\"}",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		m, err := ParseMessage(body)
		if err != nil {
			var rerr *RPCError
			if !errors.As(err, &rerr) {
				t.Fatalf("error %T is not a *RPCError", err)
			}
			return
		}
		checkAccepted(t, body, m)
	})
}

// checkAccepted checks an accepted body: valid JSON with valid members, and
// its re-encoding parses to the same message.
func checkAccepted(t *testing.T, body []byte, m Message) {
	if !json.Valid(body) {
		t.Fatal("accepted an invalid body")
	}
	for _, v := range [][]byte{m.ID, m.Params, m.Result, m.Error} {
		if v != nil && !json.Valid(v) {
			t.Fatalf("member %q is not valid JSON", v)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode accepted body: %v", err)
	}
	again, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal accepted body: %v", err)
	}
	m2, err := ParseMessage(again)
	if err != nil {
		t.Fatalf("re-parse of the accepted body: %v", err)
	}
	if m2.Method != m.Method || m2.Notification != m.Notification {
		t.Fatal("re-parse changed the message")
	}
}
