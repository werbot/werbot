package session

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

// querylogLine is the part of a querylog line query_event keeps (D §4.4).
type querylogLine struct {
	T          float64  `json:"t"` // seconds since the session start
	Kind       string   `json:"kind"`
	SQL        string   `json:"sql"`
	Command    string   `json:"command"`
	DB         string   `json:"db"`
	Classes    []string `json:"classes"`
	Tables     []string `json:"tables"`
	Decision   string   `json:"decision"`
	Rows       int64    `json:"rows"`
	DurationUS int64    `json:"duration_us"`
	Error      string   `json:"error"`
}

// maxLineSeconds keeps t inside time.Duration.
var maxLineSeconds = time.Duration(math.MaxInt64).Seconds()

// decodeLine decodes the fields of line in order until the first one that
// does not decode: all of a whole line, the leading ones of a head cut at
// maxQuerylogLine (a cut value is left out). A value that ends the input is
// cut: a whole line closes with '}', and a number cut at the end still
// decodes. whole reports that every field decoded up to the closing brace.
func decodeLine(line []byte) (l querylogLine, whole bool) {
	fields := map[string]any{"t": &l.T, "kind": &l.Kind, "sql": &l.SQL, "command": &l.Command, "db": &l.DB,
		"classes": &l.Classes, "tables": &l.Tables, "decision": &l.Decision, "rows": &l.Rows,
		"duration_us": &l.DurationUS, "error": &l.Error}
	d := json.NewDecoder(bytes.NewReader(line))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return querylogLine{}, false
	}
	for d.More() {
		key, err := d.Token()
		var v json.RawMessage
		if err != nil || d.Decode(&v) != nil || d.InputOffset() >= int64(len(line)) {
			return l, false
		}
		if dst, ok := fields[fmt.Sprint(key)]; ok && json.Unmarshal(v, dst) != nil {
			return l, false
		}
	}
	tok, err := d.Token()
	return l, err == nil && tok == json.Delim('}')
}

// queryEvent is a query_event row of a chunk without its organization and
// session, an element of the JSON array InsertQueryEvents reads.
type queryEvent struct {
	T          time.Time `json:"t"`
	Kind       string    `json:"kind"`
	Text       string    `json:"text"`
	Db         string    `json:"db"`
	Classes    []string  `json:"classes"`
	Tables     []string  `json:"tables"`
	Decision   string    `json:"decision"`
	Rows       int64     `json:"rows"`
	DurationUs int64     `json:"duration_us"`
	Error      string    `json:"error"`
}

// truncatedError is the error of a row from a cut line: e, if any, then lineTruncated.
func truncatedError(e string) string {
	if e == "" {
		return lineTruncated
	}
	return e + "; " + lineTruncated
}

// parseQuerylogChunk returns a row per line of raw, the session started at
// startedAt; a line without a kind (not JSON or none decoded) or with a t out
// of range is skipped and counted, a line that does not decode whole gets
// lineTruncated in error. rows is never nil: it marshals to a JSON array.
func parseQuerylogChunk(raw []byte, startedAt time.Time) (rows []queryEvent, skipped int) {
	rows = []queryEvent{}
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		l, whole := decodeLine(line)
		kind := ""
		if math.Abs(l.T) < maxLineSeconds {
			kind = pgText(l.Kind)
		}
		if kind == "" {
			skipped++
			continue
		}
		if !whole {
			l.Error = truncatedError(l.Error)
		}
		text := pgText(cmp.Or(l.SQL, l.Command))
		rows = append(rows, queryEvent{
			T: startedAt.Add(time.Duration(l.T * float64(time.Second))), Kind: kind,
			Text: strings.ToValidUTF8(text[:min(len(text), MaxQueryText)], ""), Db: pgText(l.DB),
			Classes: pgTexts(l.Classes), Tables: pgTexts(l.Tables), Decision: pgText(l.Decision),
			Rows: l.Rows, DurationUs: l.DurationUS, Error: pgText(l.Error),
		})
	}
	return rows, skipped
}

// pgText is s without NUL, which Postgres text refuses: a line holding one
// must not fail its chunk's job forever. Decoded JSON is valid UTF-8.
func pgText(s string) string { return strings.ReplaceAll(s, "\x00", "") }

// pgTexts is pgText of each of ss, never nil (the array columns are NOT NULL).
func pgTexts(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = pgText(s)
	}
	return out
}
