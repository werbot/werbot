package redis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func bs(s ...string) [][]byte {
	out := make([][]byte, len(s))
	for i, a := range s {
		out[i] = []byte(a)
	}
	return out
}

func TestArgsRoundTrip(t *testing.T) {
	for _, a := range [][][]byte{
		bs("SET", "k v", "a\"b", "\x00\xff", ""),
		bs("GET", "user:1"),
		bs("x'y", `a\b`, "\t\r\n", "a b c", "'"),
		bs(""),
		nil,
	} {
		got, err := SplitArgs(FormatArgs(a))
		require.NoError(t, err, FormatArgs(a))
		assert.Equal(t, a, nilIfEmpty(got), FormatArgs(a))
	}
	assert.Equal(t, `SET "k v" "a\"b" "\x00\xff" ""`, FormatArgs(bs("SET", "k v", "a\"b", "\x00\xff", "")))

	_, err := SplitArgs(`SET "a`)
	require.Error(t, err)
	got, err := SplitArgs(`GET 'x y'`)
	require.NoError(t, err)
	assert.Equal(t, bs("GET", "x y"), got)
}

func nilIfEmpty(a [][]byte) [][]byte {
	if len(a) == 0 {
		return nil
	}
	return a
}

// TestFormatArgsCanonical: every byte value survives FormatArgs and SplitArgs,
// alone, inside a longer argument and next to quotes (G4).
func TestFormatArgsCanonical(t *testing.T) {
	all := make([]byte, 256)
	for b := range 256 {
		all[b] = byte(b)
		a := [][]byte{{byte(b)}, {'a', byte(b), 'z'}, {'"', byte(b)}, {byte(b), '\''}}
		got, err := SplitArgs(FormatArgs(a))
		require.NoError(t, err, "byte %#x", b)
		require.Equal(t, a, got, "byte %#x", b)
	}
	a := [][]byte{all, []byte("tail")}
	got, err := SplitArgs(FormatArgs(a))
	require.NoError(t, err)
	assert.Equal(t, a, got)
}

// TestSplitArgsRedisCLI follows redis-cli's sdssplitargs.
func TestSplitArgsRedisCLI(t *testing.T) {
	for in, want := range map[string][][]byte{
		`  get   k  `:         bs("get", "k"),
		"a\tb\nc\rd":          bs("a", "b", "c", "d"),
		`"\x41\x6a" "\xZZ"`:   bs("Aj", "xZZ"),
		`"\n\r\t\b\a\q\\\""`:  bs("\n\r\t\b\a" + `q\"`),
		`'it\'s' 'a\b'`:       bs("it's", `a\b`),
		`ab"c d"`:             bs("abc d"),
		`a\b`:                 bs(`a\b`),
		"\v\f x":              bs("x"),
		``:                    nil,
		`""`:                  bs(""),
		`''`:                  bs(""),
		"\"a\"\v":             bs("a"),
		`set k "v"  'w'  `:    bs("set", "k", "v", "w"),
		"x\vy":                bs("x\vy"),
		`"\x4"`:               bs("x4"),
		`"é"`:                 bs("é"),
		"\xff\xfe":            bs("\xff\xfe"),
		`GET "a b" 'c d' "e"`: bs("GET", "a b", "c d", "e"),
	} {
		got, err := SplitArgs(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, nilIfEmpty(got), in)
	}
	for _, in := range []string{`"a"b`, `'a'b`, `'a`, `"a\"`, `"a\`, "a\x00b", "\"\x00\"", `x "y`} {
		_, err := SplitArgs(in)
		assert.Error(t, err, in)
	}
}

// TestAppendCommand: args go as one RESP array of bulk strings, empty and
// binary ones included (Ruling G4).
func TestAppendCommand(t *testing.T) {
	got := AppendCommand([]byte("x"), [][]byte{[]byte("SET"), {}, []byte("a\r\nb")})
	assert.Equal(t, "x*3\r\n$3\r\nSET\r\n$0\r\n\r\n$4\r\na\r\nb\r\n", string(got))
}
