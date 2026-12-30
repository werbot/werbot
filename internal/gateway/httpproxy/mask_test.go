package httpproxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/site/presets"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
	"github.com/werbot/werbot/internal/gateway/mask"
)

// maskBudget is the time MaskJSON may take for an answer of 16 KiB (D §17).
const maskBudget = 150 * time.Microsecond

var testPaths = []string{"**.root_password", "server.password", "items.*.token"}

func TestMaskJSON(t *testing.T) {
	cases := []struct {
		name  string
		paths []string
		in    string
		want  string
	}{
		{"every form of path", testPaths,
			`{"root_password":"x","server":{"password":"y","name":"n"},"items":[{"token":"t"},{"token":"u"}],"n":1.50,"o":{"root_password":{"a":1}}}`,
			`{"root_password":"[masked]","server":{"password":"[masked]","name":"n"},"items":[{"token":"[masked]"},{"token":"[masked]"}],"n":1.50,"o":{"root_password":"[masked]"}}`},
		{"a repeated key", testPaths, `{"root_password":"x","root_password":"y"}`, `{"root_password":"[masked]","root_password":"[masked]"}`},
		{"another place", testPaths, `{"password":"x","a":{"server":{"password":"y"}},"token":"t","items":{"token":"u"}}`,
			`{"password":"x","a":{"server":{"password":"y"}},"token":"t","items":{"token":"u"}}`},
		{"the end of a place", []string{"**.a.b"}, `{"a":{"b":1},"x":[{"a":{"b":2}}],"b":3}`, `{"a":{"b":"[masked]"},"x":[{"a":{"b":"[masked]"}}],"b":3}`},
		{"any key", []string{"a.*.c"}, `{"a":{"b":{"c":1},"d":{"c":2,"e":3}}}`, `{"a":{"b":{"c":"[masked]"},"d":{"c":"[masked]","e":3}}}`},
		{"every value", []string{"**.*"}, `{"a":{"b":1},"c":[2]}`, `{"a":"[masked]","c":"[masked]"}`},
		{"an array and its elements", []string{"**.keys", "list.*"}, `{"keys":["a","b"],"list":["c",{"d":1}]}`, `{"keys":"[masked]","list":["[masked]","[masked]"]}`},
		{"a key in another letter case", testPaths, `{"Root_Password":"x"}`, `{"Root_Password":"[masked]"}`},
		{"a key with an escape", testPaths, `{"root\u005fpassword":"x"}`, `{"root\u005fpassword":"[masked]"}`},
		{"a value of any type", testPaths, `[{"root_password":null},{"root_password":7},{"root_password":[1]}]`,
			`[{"root_password":"[masked]"},{"root_password":"[masked]"},{"root_password":"[masked]"}]`},
		{"spaces and order stay", testPaths, " {\n  \"z\" : 1e3 ,\n  \"root_password\" : \"x\" ,\n  \"a\" : \"\\u00e9\\/\"\n}\n",
			" {\n  \"z\" : 1e3 ,\n  \"root_password\" : \"[masked]\" ,\n  \"a\" : \"\\u00e9\\/\"\n}\n"},
		{"several values", testPaths, "{\"root_password\":\"x\"}\n\n{\"root_password\":\"y\",\"n\":1}\n", "{\"root_password\":\"[masked]\"}\n\n{\"root_password\":\"[masked]\",\"n\":1}\n"},
		{"a byte order mark", testPaths, "\ufeff{\"root_password\":\"x\"}", `{"root_password":"[masked]"}`},
		{"bad UTF-8", testPaths, "{\"root_password\":\"x\xff\",\"a\":\"\xff\"}", "{\"root_password\":\"[masked]\",\"a\":\"\xff\"}"},
		{"nothing to mask", testPaths, `{"a":[1,"b",null,true]}`, `{"a":[1,"b",null,true]}`},
		{"no paths", nil, `{"root_password":"x"`, `{"root_password":"x"`},
		{"cut off", testPaths, `{`, Masked},
		{"cut off in a later value", testPaths, `{"a":1}{"root_password":"x`, Masked},
		{"text after the value", testPaths, `{"root_password":"x"},`, Masked},
		{"not JSON", testPaths, `root_password=x`, Masked},
		{"empty", testPaths, ``, Masked},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := []byte(c.in)
			assert.Equal(t, c.want, string(MaskJSON(in, c.paths)))
			assert.Equal(t, c.in, string(in), "the body itself is not changed")
		})
	}
}

// Output masking of a JSON body works on its decoded strings: an escape does
// not hide a value, a number is a value too, and the result is still JSON.
func TestRewriteJSONMasksValues(t *testing.T) {
	const secret = "s3cr/t<value>" //nolint:gosec // a marker
	m := func(b []byte) []byte { return mask.Bytes(b, [][]byte{[]byte(secret), []byte("90210007")}, true) }
	cases := []struct{ name, in, want string }{
		{"plain", `{"a":"x s3cr/t<value> y","b":1}`, `{"a":"x [masked] y","b":1}`},
		{"escaped", `{"a":"s3cr\/t\u003cvalue\u003e","b":"\/"}`, `{"a":"[masked]","b":"\/"}`},
		{"key", `{"s3cr/t<value>":{"b":"c"},"n":1}`, `{"[masked]":{"b":"c"},"n":1}`},
		{"key and value", `{"s3cr/t<value>":"s3cr/t<value>"}`, `{"[masked]":"[masked]"}`},
		{"element", `["s3cr/t<value>",true,null]`, `["[masked]",true,null]`},
		{"number", `{"a":90210007,"b":90210}`, `{"a":"[masked]","b":90210}`},
		{"value alone", `"s3cr/t<value>"`, `"[masked]"`},
		{"secret-named key", `{"api_token":"Zx81kQ27vB","name":"web","password":"short"}`, `{"api_token":"[masked]","name":"web","password":"short"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := rewriteJSON([]byte(c.in), nil, m)
			require.NoError(t, err)
			assert.Equal(t, c.want, string(out))
		})
	}
}

func FuzzMaskJSON(f *testing.F) {
	for _, s := range []string{`{"root_password":"x","server":{"password":"y","name":"n"},"items":[{"token":"t"}],"n":1.50,"o":{"root_password":{"a":1}}}`,
		`{"root_password":"x","root_password":"y"}`, `{"root\u005fpassword":"x"}`, "{\"root_password\":1}\n{\"a\":[]}", `{`, `[]`, `"a"`, " ", "\ufeff{}", "{\"\xff\":\"\xff\"}"} {
		f.Add([]byte(s))
	}
	keep := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("SECRET"), []byte("x")) }
	f.Fuzz(func(t *testing.T, in []byte) {
		out := MaskJSON(in, testPaths)
		if again := MaskJSON(out, testPaths); !bytes.Equal(again, out) {
			t.Fatalf("not idempotent: %q -> %q -> %q", in, out, again)
		}
		if !json.Valid(in) {
			return
		}
		if masked, err := rewriteJSON(in, nil, keep); err != nil || !json.Valid(masked) {
			t.Fatalf("%q became %q (%v)", in, masked, err)
		}
		checkMasked(t, in, out)
	})
}

// checkMasked fails unless out, of the valid JSON in, is JSON without a value
// left in root_password.
func checkMasked(t *testing.T, in, out []byte) {
	t.Helper()
	if !json.Valid(out) {
		t.Fatalf("%q became %q", in, out)
	}
	var doc map[string]any
	if json.Unmarshal(out, &doc) != nil { // no object
		return
	}
	if v, ok := doc["root_password"]; ok && v != "[masked]" {
		t.Fatalf("the field is left in %q", out)
	}
}

// serverList is a list of servers as the Hetzner Cloud API answers it, compact,
// of at least size bytes.
func serverList(size int) []byte {
	var b strings.Builder
	b.WriteString(`{"servers":[`)
	for i := 0; b.Len() < size; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":%d,"name":"web-%d","status":"running","created":"2026-12-01T10:00:00+00:00",`+
			`"public_net":{"ipv4":{"ip":"192.0.2.%d","blocked":false,"dns_ptr":"web-%d.example.test"},"floating_ips":[]},`+
			`"server_type":{"id":22,"name":"cpx11","cores":2,"memory":2.0,"disk":40,"prices":[{"location":"fsn1","price_hourly":{"net":"0.0066","gross":"0.0078"}}]},`+
			`"root_password":"bench-password","labels":{"env":"prod","team":"core"},"volumes":[4711,4712],"locked":false}`, 1000+i, i, i%250, i)
	}
	b.WriteString(`]}`)
	return []byte(b.String())
}

func hetznerPaths(t testing.TB) []string {
	t.Helper()
	p, ok := presets.Lookup("hetzner")
	require.True(t, ok)
	require.NotEmpty(t, p.MaskJSON)
	return p.MaskJSON
}

// BenchmarkMaskJSON masks a list answer of 16 KiB; TestHotPathMaskJSON holds
// the budget.
func BenchmarkMaskJSON(b *testing.B) {
	body, paths := serverList(16<<10), hetznerPaths(b)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		MaskJSON(body, paths)
	}
}

// BenchmarkAgentAnswer is the same answer with the session's output masking.
func BenchmarkAgentAnswer(b *testing.B) {
	body, paths := serverList(16<<10), splitPaths(hetznerPaths(b))
	m := func(p []byte) []byte { return mask.Bytes(p, [][]byte{[]byte("bench-credential")}, true) }
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := rewriteJSON(body, paths, m); err != nil {
			b.Fatal(err)
		}
	}
}

func TestHotPathMaskJSON(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	body, paths := serverList(16<<10), hetznerPaths(t)
	hotpath.BestOf(t, func() (bool, string) {
		d := time.Duration(testing.Benchmark(func(b *testing.B) {
			for b.Loop() {
				MaskJSON(body, paths)
			}
		}).NsPerOp())
		return d <= maskBudget, fmt.Sprintf("16 KiB in %v (budget %v)", d, maskBudget)
	})
}
