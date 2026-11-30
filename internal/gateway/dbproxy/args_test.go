package dbproxy_test

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cedar-policy/cedar-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

// budgetArgsToCedar is the budget of one conversion of argsDoc (spec 13 §4.1).
const budgetArgsToCedar = 20 * time.Microsecond

func TestArgsToCedar(t *testing.T) {
	r, err := dbproxy.ArgsToCedar(json.RawMessage(`{"n":5,"f":1.5,"s":"x","b":true,"c":false,"z":null,"a":[1,"x"],"o":{"k":2}}`))
	require.NoError(t, err)
	want := cedar.NewRecord(cedar.RecordMap{
		"n": cedar.Long(5), "f": cedar.String("1.5"), "s": cedar.String("x"), "b": cedar.Boolean(true), "c": cedar.Boolean(false),
		"z": cedar.String("null"), "a": cedar.NewSet(cedar.Long(1), cedar.String("x")),
		"o": cedar.NewRecord(cedar.RecordMap{"k": cedar.Long(2)}),
	})
	assert.True(t, want.Equal(r), "got %s", r)

	for text, v := range map[string]cedar.Value{
		`{"v":9223372036854775807}`:  cedar.Long(9223372036854775807),
		`{"v":-9223372036854775808}`: cedar.Long(-9223372036854775808),
		`{"v":9223372036854775808}`:  cedar.String("9223372036854775808"),
		`{"v":-0.5}`:                 cedar.String("-0.5"),
		// Ruling T2-a: every spelling of an integer that fits int64 is a Long.
		`{"v":1e3}`:                      cedar.Long(1000),
		`{"v":1E+3}`:                     cedar.Long(1000),
		`{"v":1000.0}`:                   cedar.Long(1000),
		`{"v":1000.000e0}`:               cedar.Long(1000),
		`{"v":0.1e4}`:                    cedar.Long(1000),
		`{"v":100000e-2}`:                cedar.Long(1000),
		`{"v":-0}`:                       cedar.Long(0),
		`{"v":-0.0e9}`:                   cedar.Long(0),
		`{"v":9223372036854775807.0}`:    cedar.Long(9223372036854775807),
		`{"v":-9.223372036854775808e18}`: cedar.Long(-9223372036854775808),
		`{"v":9.223372036854775808e18}`:  cedar.String("9.223372036854775808e18"),
		`{"v":1.25e1}`:                   cedar.String("1.25e1"),
		`{"v":1e-2}`:                     cedar.String("1e-2"),
		`{"v":1E400}`:                    cedar.String("1E400"),
		`{"v":1e9223372036854775807}`:    cedar.String("1e9223372036854775807"),
		`{"v":10e9223372036854775807}`:   cedar.String("10e9223372036854775807"),
		`{"v":0.1e-9223372036854775808}`: cedar.String("0.1e-9223372036854775808"),
		`{"v":1e99999999999999999999}`:   cedar.String("1e99999999999999999999"),
		`{"v":1e-99999999999999999999}`:  cedar.String("1e-99999999999999999999"),
	} {
		r, err := dbproxy.ArgsToCedar(json.RawMessage(text))
		require.NoError(t, err, text)
		got, _ := r.Get("v")
		assert.Equal(t, v, got, text)
	}

	for _, empty := range []json.RawMessage{nil, json.RawMessage(`null`), json.RawMessage(` null `), json.RawMessage(`{}`)} {
		r, err := dbproxy.ArgsToCedar(empty)
		require.NoError(t, err, string(empty))
		assert.Zero(t, r.Len(), string(empty))
	}
}

func TestArgsToCedarRejects(t *testing.T) {
	for name, text := range map[string]string{
		"array":             `[1]`,
		"number":            `5`,
		"string":            `"x"`,
		"not JSON":          `{"a":`,
		"trailing data":     `{"a":1} {"b":2}`,
		"trailing }":        `{"a":1}}`,
		"duplicate":         `{"a":1,"a":2}`,
		"escaped duplicate": `{"a":1,"\u0061":2}`,
		"bad UTF-8":         "{\"a\":\"\xff\"}",
		"bad UTF-8 name":    "{\"\xff\":1}",
	} {
		_, err := dbproxy.ArgsToCedar(json.RawMessage(text))
		assert.Error(t, err, name)
	}

	_, err := dbproxy.ArgsToCedar(json.RawMessage(nested(dbproxy.MaxArgsDepth)))
	require.NoError(t, err, "depth 8 converts")
	_, err = dbproxy.ArgsToCedar(json.RawMessage(nested(dbproxy.MaxArgsDepth + 1)))
	assert.ErrorContains(t, err, "arguments are nested too deeply")
	_, err = dbproxy.ArgsToCedar(json.RawMessage(`{"a":` + strings.Repeat("[", dbproxy.MaxArgsDepth) + strings.Repeat("]", dbproxy.MaxArgsDepth) + `}`))
	assert.ErrorContains(t, err, "arguments are nested too deeply", "arrays count toward the depth")
}

// TestArgsToCedarText converts escaped and spaced names and strings: the
// value of each, never its JSON text.
func TestArgsToCedarText(t *testing.T) {
	r, err := dbproxy.ArgsToCedar(json.RawMessage(` { "e\u0073c" : "a\"b\\c\u00e9" , "ws" :  "x y" , "n" : 12 , "f" : 1.50 } `))
	require.NoError(t, err)
	want := cedar.NewRecord(cedar.RecordMap{
		"esc": cedar.String(`a"b\cé`), "ws": cedar.String("x y"), "n": cedar.Long(12), "f": cedar.String("1.50"),
	})
	assert.True(t, want.Equal(r), "got %s", r)
}

// TestArgsToCedarReuse converts after a failed and a larger conversion: the
// pooled reader leaks no member of an earlier object into a later one.
func TestArgsToCedarReuse(t *testing.T) {
	_, err := dbproxy.ArgsToCedar(json.RawMessage(`{"a":{"x":1,"y":2},"b":[1,2,3],"c":{"k":1,"k":2}}`))
	require.Error(t, err)
	r, err := dbproxy.ArgsToCedar(json.RawMessage(`{"a":{"z":3},"b":[4]}`))
	require.NoError(t, err)
	want := cedar.NewRecord(cedar.RecordMap{"a": cedar.NewRecord(cedar.RecordMap{"z": cedar.Long(3)}), "b": cedar.NewSet(cedar.Long(4))})
	assert.True(t, want.Equal(r), "got %s", r)
}

// nested is depth objects nested in one another.
func nested(depth int) string {
	return strings.Repeat(`{"a":`, depth-1) + `{}` + strings.Repeat(`}`, depth-1)
}

// argsDoc is a 1 KiB argument object of 20 keys nested 3 deep.
func argsDoc() json.RawMessage {
	var b strings.Builder
	b.WriteString("{")
	for i := range 20 {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`"argument_` + strconv.Itoa(i) + `":`)
		switch i % 4 {
		case 0:
			b.WriteString(`{"inner":{"leaf":"value of the nested key, a bit longer","n":` + strconv.Itoa(i) + `}}`)
		case 1:
			b.WriteString(strconv.Itoa(i * 1000))
		case 2:
			b.WriteString(`"a plain string argument of some length, padded to size"`)
		default:
			b.WriteString(`[1,"two",3.5,true]`)
		}
	}
	b.WriteString("}")
	return json.RawMessage(b.String())
}

// BenchmarkArgsToCedar converts argsDoc. It reports only;
// TestHotPathArgsToCedar holds the budget.
func BenchmarkArgsToCedar(b *testing.B) {
	doc := argsDoc()
	b.SetBytes(int64(len(doc)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := dbproxy.ArgsToCedar(doc); err != nil {
			b.Fatal(err)
		}
	}
}

// TestHotPathArgsToCedar holds BenchmarkArgsToCedar at budgetArgsToCedar
// per conversion in one of hotpath.Attempts attempts. It runs only with
// HOT_BUDGET=1 (make bench-hot) and alone.
func TestHotPathArgsToCedar(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	require.InDelta(t, 1024, len(argsDoc()), 128, "argsDoc is about 1 KiB")
	hotpath.BestOf(t, func() (bool, string) {
		r := testing.Benchmark(BenchmarkArgsToCedar)
		per := time.Duration(r.NsPerOp())
		return per <= budgetArgsToCedar, "ArgsToCedar " + per.String() + "/op"
	})
}
