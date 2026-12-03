package session

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// QuerylogSample is one querylog chunk of a query, an execute, a tool call
// and a file operation (stage 23b), as the gateway writes them.
const QuerylogSample = `{"t":1.5,"kind":"query","decision":"allow","classes":["read"],"rows":3,"duration_us":120,"sql":"SELECT * FROM users","db":"app","tables":["users"],"params":["1"]}
{"t":2,"kind":"execute","decision":"deny","classes":["write"],"sql":"DELETE FROM users WHERE id = $1","error":"denied by policy","tables":["users"],"statement":"s1","policy_ids":["p1"]}
{"t":2.25,"kind":"tool_call","decision":"allow","duration_us":900,"command":"query {\"sql\":\"SELECT 1\"}"}
{"t":3,"kind":"file","bytes":2048,"sha256":"ab12","command":"open /srv/a"}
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

// A number cut at the end of a head is left out, never stored as its
// leading digits; the row is marked truncated.
func TestParseQuerylogCutNumber(t *testing.T) {
	rows, _ := parseQuerylogChunk([]byte(`{"t":1,"kind":"q","sql":"a","duration_us":7,"rows":123`), time.Now())
	if len(rows) != 1 || rows[0].Rows != 0 || rows[0].DurationUs != 7 || rows[0].Error != lineTruncated {
		t.Fatalf("rows %+v", rows)
	}
}

// The head of a gateway line padded past maxQuerylogLine (json.Marshal
// escapes '<' six-fold) keeps the classes and decision the gateway writes
// before the text (Ruling T4-e).
func TestParseQuerylogPaddedHead(t *testing.T) {
	pad := `"` + strings.Repeat(`\u003c`, 64<<10) + `"`
	line := `{"t":2,"kind":"execute","decision":"deny","classes":["drop","secrets"],"sql":` + pad + `,"db":"app","tables":["users"],"params":[` +
		pad + `],"statement":` + pad + `}`
	if len(line) <= maxQuerylogLine {
		t.Fatalf("line of %d bytes", len(line))
	}
	rows, _ := parseQuerylogChunk([]byte(line[:maxQuerylogLine]), time.Now())
	if len(rows) != 1 || rows[0].Decision != "deny" || strings.Join(rows[0].Classes, ",") != "drop,secrets" || rows[0].Error != lineTruncated {
		t.Fatalf("rows %+v", rows)
	}
}
