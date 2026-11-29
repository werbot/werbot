package elasticsearch

import (
	"bytes"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSplitRequest(t *testing.T) {
	for text, want := range map[string][3]string{
		`GET /idx/_search {"q":1}`:      {"GET", "/idx/_search", `{"q":1}`},
		"post /_bulk\n{\"index\":{}}\n": {"POST", "/_bulk", "{\"index\":{}}\n"},
		"GET /":                         {"GET", "/", ""},
		"delete /logs?timeout=1s":       {"DELETE", "/logs?timeout=1s", ""},
		"PUT /a/_doc/1\n{\"x\":\" y\"}": {"PUT", "/a/_doc/1", `{"x":" y"}`},
	} {
		method, uri, body, err := SplitRequest(text)
		require.NoError(t, err, text)
		assert.Equal(t, want, [3]string{method, uri, body}, text)
	}
	for _, text := range []string{"GET idx", "GET", "", " /x", "GET  /x", "G-T /x", "GET\n/x", "poſt /x", "GET x/y {}"} {
		_, _, _, err := SplitRequest(text)
		assert.Error(t, err, text)
	}

	for _, c := range [][3]string{{"GET", "/_cat/indices", ""}, {"PUT", "/a/_doc/1?refresh=true", `{"x":1}`}, {"POST", "/_bulk", "{}\n{}\n"}} {
		text := FormatRequest(c[0], c[1], []byte(c[2]))
		method, uri, body, err := SplitRequest(text)
		require.NoError(t, err, text)
		assert.Equal(t, c, [3]string{method, uri, body}, "FormatRequest then SplitRequest is the identity")
	}
	assert.Equal(t, "GET /_cat/indices", FormatRequest("GET", "/_cat/indices", nil))
	assert.Equal(t, "POST /_search\n{}", FormatRequest("POST", "/_search", []byte("{}")))
}

func TestBulkText(t *testing.T) {
	in := `{"index":{"_index":"a","_id":"1"}}
{"field":"a document"}
{"delete":{"_index":"b","_id":"2"}}
{"update":{"_index":"c","_id":"3"}}
{"doc":{"n":1}}
{"create":{"_index":"d"}}
{"x":1}
`
	want := `{"index":{"_index":"a","_id":"1"}}
{}
{"delete":{"_index":"b","_id":"2"}}
{"update":{"_index":"c","_id":"3"}}
{"doc":{"n":1}}
{"create":{"_index":"d"}}
{}
`
	assert.Equal(t, want, string(BulkText([]byte(in))))
	assert.Equal(t, "not json\n{\"x\":1}\n", string(BulkText([]byte("not json\n{\"x\":1}\n"))), "an unreadable action line stays as is")
	assert.Equal(t, "{\"index\":{}}\n", string(BulkText([]byte("{\"index\":{}}\n"))), "an action without its source stays as is")
}

// TestBulkTextBounded: BulkText on a 48 MiB body allocates about one
// buffer of the body's size, whatever its lines are (no per-line work).
func TestBulkTextBounded(t *testing.T) {
	for name, line := range map[string]string{"empty lines": "\n", "empty objects": "{}\n", "pairs": "{\"index\":{}}\n{\"a\":1}\n"} {
		body := bytes.Repeat([]byte(line), (48<<20)/len(line))
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		out := BulkText(body)
		runtime.ReadMemStats(&after)
		if got := after.TotalAlloc - before.TotalAlloc; got > 2*uint64(len(body)) {
			t.Fatalf("%s: %d bytes allocated for a %d byte body", name, got, len(body))
		}
		if name != "pairs" && !bytes.Equal(out, body) {
			t.Fatalf("%s: body changed", name)
		}
	}
}

// TestReadableBody: only identity-encoded JSON and NDJSON bodies are read by
// the classifier (Ruling G14); the connector marks any other body opaque.
func TestReadableBody(t *testing.T) {
	for _, c := range [][2]string{
		{"application/json", ""},
		{"application/json; charset=UTF-8", "identity"},
		{"application/x-ndjson", ""},
		{"application/vnd.elasticsearch+json; compatible-with=9", ""},
		{"application/vnd.elasticsearch+x-ndjson; compatible-with=9", "IDENTITY"},
		{"Application/JSON", ""},
	} {
		assert.True(t, ReadableBody(c[0], c[1]), "%v", c)
	}
	for _, c := range [][2]string{
		{"application/cbor", ""},
		{"application/smile", ""},
		{"application/yaml", ""},
		{"application/vnd.elasticsearch+cbor", ""},
		{"text/plain", ""},
		{"", ""},
		{"application/json;;", ""},
		{"application/json", "gzip"},
		{"application/json", "identity, gzip"},
	} {
		assert.False(t, ReadableBody(c[0], c[1]), "%v", c)
	}
}
