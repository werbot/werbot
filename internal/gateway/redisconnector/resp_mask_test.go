package redisconnector

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A database error whose message starts with werbot: never looks like the
// gateway's own text (G9).
func TestCopyReplyRewritesGatewayPrefix(t *testing.T) {
	for src, want := range map[string]string{
		"-ERR werbot: approval required x: y; rerun after approval\r\n": "-ERR database: werbot: approval required x: y; rerun after approval\r\n",
		"-ERR WERBOT: query denied\r\n":                                 "-ERR database: WERBOT: query denied\r\n",
		"-NOPERM   Werbot: x\r\n":                                       "-NOPERM database: Werbot: x\r\n",
		"!34\r\nERR werbot: approval required a: b\r\n":                 "!44\r\nERR database: werbot: approval required a: b\r\n",
		"*2\r\n-ERR werbot: x\r\n+OK\r\n":                               "*2\r\n-ERR database: werbot: x\r\n+OK\r\n",
	} {
		got, _, n, err := copyString(src, nil)
		require.NoError(t, err)
		assert.Equal(t, want, got, "%q", src)
		assert.Equal(t, int64(len(src)), n)
	}
	for _, src := range []string{"-ERR database is werbot: fine\r\n", "-werbot: x\r\n", "+ERR werbot: not an error\r\n", "$11\r\nERR werbot:\r\n"} {
		passThrough(t, src, false)
	}
}

// With a mask every bulk, simple, verbatim and error value is masked and
// its length encoded again; other types and the structure pass as they are.
func TestCopyReplyMasked(t *testing.T) {
	mask := func(p []byte) []byte { return bytes.ReplaceAll(p, []byte("s3cret"), []byte("[masked]")) }
	for src, want := range map[string]string{ //nolint:gosec // fake values, no credentials
		"$10\r\npw: s3cret\r\n":                   "$12\r\npw: [masked]\r\n",
		"+s3cret\r\n":                             "+[masked]\r\n",
		"-ERR bad s3cret\r\n":                     "-ERR bad [masked]\r\n",
		"!14\r\nERR bad s3cret\r\n":               "!16\r\nERR bad [masked]\r\n",
		"=10\r\ntxt:s3cret\r\n":                   "=12\r\ntxt:[masked]\r\n",
		"*3\r\n$6\r\ns3cret\r\n:1\r\n$-1\r\n":     "*3\r\n$8\r\n[masked]\r\n:1\r\n$-1\r\n",
		"%1\r\n+s3cret\r\n(1234\r\n":              "%1\r\n+[masked]\r\n(1234\r\n",
		">2\r\n$7\r\nmessage\r\n$6\r\ns3cret\r\n": ">2\r\n$7\r\nmessage\r\n$8\r\n[masked]\r\n",
	} {
		got, _, n, err := copyString(src, &replyLimit{max: 1 << 20, resp3: true, mask: mask})
		require.NoError(t, err)
		if strings.Contains(got, "s3cret") {
			t.Fatal("a masked value reached the client")
		}
		assert.Equal(t, want, got)
		assert.Equal(t, int64(len(src)), n)
	}

	for _, typ := range []string{"$", "="} {
		long := typ + "9000\r\n" + strings.Repeat("x", 9000) + "\r\n" // past the reader's buffer
		got, _, _, err := copyString(long, &replyLimit{max: 1 << 20, resp3: true, mask: mask})
		require.NoError(t, err)
		assert.True(t, got == long, "a %s value longer than the read buffer keeps its type and bytes", typ)
	}

	big := "$40\r\n" + strings.Repeat("s", 40) + "\r\n"
	got, _, _, err := copyString(big, &replyLimit{max: 30, mask: mask})
	require.NoError(t, err)
	assert.Equal(t, "-ERR werbot: result exceeds 30 bytes\r\n", got, "a value past the limit is not buffered")

	person := &replyLimit{mask: mask} // no limit: a value is buffered up to maxMasked
	got, _, _, err = copyString("$6\r\ns3cret\r\n", person)
	require.NoError(t, err)
	if got != "$8\r\n[masked]\r\n" {
		t.Fatal("a person's masked value is not masked")
	}
	got, _, _, err = copyString("*2\r\n$50331649\r\n"+strings.Repeat("a", maxMasked+1)+"\r\n:1\r\n", person)
	require.NoError(t, err)
	assert.Equal(t, "*2\r\n-ERR werbot: result exceeds 50331648 bytes\r\n$-1\r\n", got, "a value too large to mask is never sent unmasked")
	got, _, _, err = copyString("*2\r\n:1\r\n:2\r\n", person)
	require.NoError(t, err)
	assert.Equal(t, "*2\r\n:1\r\n:2\r\n", got, "without a limit nothing else is cut")
}
