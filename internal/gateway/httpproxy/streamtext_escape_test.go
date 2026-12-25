package httpproxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// In a streamed text an escape of JSON is the character it stands for, wherever the
// JSON begins and the reads cut it, so the filter finds a value written with one.
func TestStreamTextEscapes(t *testing.T) {
	const esc = `\u0034\u003111111111111111` // testPAN, which is not in it
	for _, c := range []struct{ name, body, want string }{
		{"json", `{"card":"` + esc + `"}` + "\n", `{"card":"[pan]"}` + "\n"},
		{"json behind a time", `2026-01-01T00:00:00Z {"card":"` + esc + `"}` + "\n", `2026-01-01T00:00:00Z {"card":"[pan]"}` + "\n"},
		{"json that is cut off", `{"card":"` + esc, `{"card":"[pan]`},
		{"every digit", strings.Repeat(`\u0031`, 3) + "\n" + `\u0034` + strings.Repeat(`\u0031`, 15) + "\n", "111\n[pan]\n"},
		{"another character", `{"a":"\u003cb\u003e \u00e9"}` + "\n", `{"a":"<b> é"}` + "\n"},
		{"what would change the JSON", `{"a":"\u0022\u005c"}` + "\n", `{"a":"\u0022\u005c"}` + "\n"},
		{"what a terminal obeys", `\u001b[2J \u009b2J \u202e \u0000` + "\n", `\u001b[2J \u009b2J \u202e \u0000` + "\n"},
		{"half of a pair", `\ud83d\ude00` + "\n", `\ud83d\ude00` + "\n"},
		{"a backslash that is escaped", `{"a":"\\u0034"}` + "\n", `{"a":"\\u0034"}` + "\n"},
		{"no escape", `C:\users \u12 \u12g4 \x` + "\n", `C:\users \u12 \u12g4 \x` + "\n"},
		{"an end within one", `a \u00`, `a \u00`},
		{"a backslash at the end", `a \`, `a \`},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := answering(t, http.StatusOK, map[string]string{"Content-Type": "text/plain"}, c.body)
			p, _ := streamProxy(t, u, gateway.SessionHooks{}, StreamText)
			require.Equal(t, c.body, do(p, get("/x")).Body.String(), "positive control: no filter")
			h := gateway.SessionHooks{Filter: gateway.NewFilter(&streamFilter{})}
			p, _ = streamProxy(t, u, h, StreamText)
			assert.Equal(t, c.want, do(p, get("/x")).Body.String())

			parts := make(chan string) // a read for each byte
			p, _ = streamProxy(t, flushing(t, "text/plain", parts), h, StreamText)
			go func() {
				defer close(parts)
				for i := range len(c.body) {
					parts <- c.body[i : i+1]
				}
			}()
			assert.Equal(t, c.want, do(p, get("/x")).Body.String(), "byte by byte")
		})
	}
}

// A NUL byte is found also behind an escape that two reads share, and markup, where
// a decoded character would be read as a part of it, is refused.
func TestStreamTextRefused(t *testing.T) {
	h := gateway.SessionHooks{Filter: gateway.NewFilter(&streamFilter{})}
	src, up := io.Pipe()
	r := &textReader{src: src, filter: h.Filter, foreign: errLongLine} // any error of its own
	go func() {
		_, _ = io.WriteString(up, `a\n\u00`)
		_, _ = io.WriteString(up, "31 abc\x00")
		_ = up.Close()
	}()
	var err error
	for err == nil {
		_, err = r.next()
	}
	require.ErrorIs(t, err, errLongLine)
	require.NoError(t, r.Close())

	for ctype, refused := range map[string]bool{"text/x-log": false, "text/csv; charset=utf-8": false, "text/html; charset=utf-8": true, "Text/XML": true} {
		u := answering(t, http.StatusOK, map[string]string{"Content-Type": ctype}, `<script>"\u003cb\u003e"</script>`)
		p, _ := streamProxy(t, u, h, StreamText)
		w := do(p, get("/x"))
		if !refused {
			assert.Equal(t, `<script>"<b>"</script>`, w.Body.String(), ctype)
			continue
		}
		mt, _, _ := strings.Cut(strings.ToLower(ctype), ";")
		assert.Equal(t, "werbot: response format "+mt+" cannot be masked", refusalOf(t, w, http.StatusBadGateway).Error)
	}
}

// The JSON of a text keeps its values, wherever a read ends.
func TestUnescapeKeepsValues(t *testing.T) {
	for _, doc := range []string{`"\u0061\u0434\u00E9\u4e2d"`, `"\u0022\u005c\u005C\u002f"`, `"\\u0034\\\u0034\\\\u0034"`, `"\u0000\u001b\u009b\u202e\ufffd"`,
		`"\ud83d\ude00 \ud83d \u0034"`, `"\"\u0034\"\n\u000a"`} {
		var want string
		require.NoError(t, json.Unmarshal([]byte(doc), &want))
		for at := range len(doc) + 1 {
			first, cut := unescape([]byte(doc[:at]))
			second, rest := unescape(append(bytes.Clone(cut), doc[at:]...))
			require.Empty(t, rest)
			var got string
			require.NoError(t, json.Unmarshal(append(bytes.Clone(first), second...), &got), doc)
			require.Equal(t, want, got, doc)
		}
	}
}
