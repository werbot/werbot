package session

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// QuerylogSample is one querylog chunk of a query, an execute, a tool call
// and a file operation (stage 23b), as the gateway writes them.
const QuerylogSample = `{"t":1.5,"kind":"query","sql":"SELECT * FROM users","db":"app","params":["1"],"classes":["read"],"tables":["users"],"decision":"allow","rows":3,"duration_us":120}
{"t":2,"kind":"execute","sql":"DELETE FROM users WHERE id = $1","statement":"s1","classes":["write"],"tables":["users"],"decision":"deny","policy_ids":["p1"],"error":"denied by policy"}
{"t":2.25,"kind":"tool_call","command":"query {\"sql\":\"SELECT 1\"}","decision":"allow","duration_us":900}
{"t":3,"kind":"file","command":"open /srv/a","bytes":2048,"sha256":"ab12"}
`

// parseQuerylogChunk never panics; every row is storable as Postgres text:
// a non-empty kind, text of at most MaxQueryText bytes, valid UTF-8 and no NUL.
func FuzzQuerylogChunk(f *testing.F) {
	f.Add([]byte(QuerylogSample))
	f.Add([]byte("not json\n{\"t\":1}\n{\"t\":1e300,\"kind\":\"query\"}\n{\"kind\":\"q\\u0000\",\"sql\":\"a\\u0000b\"}"))
	f.Add([]byte(`{"t":2,"kind":"execute","sql":"DELETE FROM users","tables":["\u003c\u003c` + "\n")) // a head cut at maxQuerylogLine
	f.Fuzz(func(t *testing.T, raw []byte) {
		rows, skipped := parseQuerylogChunk(raw, time.Now())
		if lines := strings.Count(string(raw), "\n") + 1; len(rows)+skipped > lines {
			t.Fatalf("%d rows and %d skipped from %d lines", len(rows), skipped, lines)
		}
		for _, r := range rows {
			if len(r.Text) > MaxQueryText {
				t.Fatalf("text of %d bytes", len(r.Text))
			}
			if r.Kind == "" {
				t.Fatal("empty kind")
			}
			for _, s := range append([]string{r.Kind, r.Text, r.Db, r.Decision, r.Error}, append(r.Classes, r.Tables...)...) {
				if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
					t.Fatalf("not storable as text: %q", s)
				}
			}
			if r.Classes == nil || r.Tables == nil {
				t.Fatal("nil array: query_event arrays are NOT NULL")
			}
		}
	})
}

// A row from a line that does not decode whole keeps the error it decoded and
// is marked truncated (Ruling T4-e); a whole line is not.
func TestParseQuerylogTruncatedError(t *testing.T) {
	rows, skipped := parseQuerylogChunk([]byte(`{"t":1,"kind":"q","sql":"a","error":"boom"}`+"\n"+
		`{"t":1,"kind":"q","sql":"b","error":"boom","tables":["x`+"\n"+`{"t":1,"kind":"q","sql":"c","tables":["x`), time.Now())
	if skipped != 0 || len(rows) != 3 {
		t.Fatalf("%d rows, %d skipped", len(rows), skipped)
	}
	for i, want := range []string{"boom", "boom; querylog line truncated", "querylog line truncated"} {
		if rows[i].Error != want {
			t.Errorf("row %d error %q, want %q", i, rows[i].Error, want)
		}
	}
}
