package elasticsearch

import (
	"bytes"
	"errors"
	"iter"
	"mime"
	"strings"
)

// errRequest is the error of a text that is not "METHOD /path[?query][ body]".
var errRequest = errors.New("elasticsearch: request must be METHOD /path, then a space or a newline and the body")

// FormatRequest is the operation text of a request: "METHOD /path?query",
// then a newline and the body when the body is not empty.
func FormatRequest(method, requestURI string, body []byte) string {
	text := method + " " + requestURI
	if len(body) > 0 {
		text += "\n" + string(body)
	}
	return text
}

// SplitRequest splits an operation text into its upper-case method, its
// request URI (starting with "/") and its body. The method ends at the first
// space; the URI at the next space or newline, which is not part of the body.
func SplitRequest(text string) (method, requestURI, body string, err error) {
	method, rest, ok := strings.Cut(text, " ")
	if !ok || !letters(method) {
		return "", "", "", errRequest
	}
	end := strings.IndexAny(rest, " \n")
	if end < 0 {
		end = len(rest)
	}
	requestURI = rest[:end]
	if !strings.HasPrefix(requestURI, "/") {
		return "", "", "", errRequest
	}
	if end < len(rest) {
		body = rest[end+1:]
	}
	return strings.ToUpper(method), requestURI, body, nil
}

// letters reports whether s is a non-empty run of ASCII letters.
func letters(s string) bool {
	for _, c := range []byte(s) {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return s != ""
}

// BulkText is the body of a _bulk request as it enters the operation text:
// the source line of each index and create action becomes "{}"; action,
// update and delete lines stay as they are. Lines are taken by position, as
// Elasticsearch takes them (bulkLines); the body is not decoded and the
// result is one buffer of about len(body).
func BulkText(body []byte) []byte {
	out := make([]byte, 0, len(body))
	for line, r := range bulkLines(body) {
		if !r.source || r.action == "update" {
			out = append(out, line...)
			continue
		}
		out = append(out, "{}"...)
		if bytes.HasSuffix(line, []byte("\n")) {
			out = append(out, '\n')
		}
	}
	return out
}

// bulkRole is the part a line plays in a _bulk body.
type bulkRole struct {
	action string // the action the line starts, or the source line belongs to; "" for neither
	source bool   // the line follows an index, create or update action line
}

// bulkLines yields the lines of a _bulk body (with their newline) by
// position: the line after an index, create or update action line is its
// source; any other line is an action line when actionName names one.
func bulkLines(body []byte) iter.Seq2[[]byte, bulkRole] {
	return func(yield func([]byte, bulkRole) bool) {
		due := ""
		for line := range bytes.Lines(body) {
			r := bulkRole{action: due, source: due != ""}
			if !r.source {
				r.action = actionName(line)
			}
			due = ""
			if !r.source && r.action != "delete" {
				due = r.action
			}
			if !yield(line, r) {
				return
			}
		}
	}
}

// bulkActions are the actions of a _bulk body.
var bulkActions = []string{"index", "create", "update", "delete"}

// actionName is the action a _bulk action line starts with ({"<action>":{
// with JSON whitespace between the tokens), "" for any other line. It does
// not decode the line: the classifier checks action lines in full.
func actionName(line []byte) string {
	rest, ok := token(line, '{')
	if ok {
		rest, ok = token(rest, '"')
	}
	var name []byte
	if ok {
		name, rest, ok = bytes.Cut(rest, []byte(`"`))
	}
	if ok {
		rest, ok = token(rest, ':')
	}
	if ok {
		_, ok = token(rest, '{')
	}
	if !ok {
		return ""
	}
	for _, a := range bulkActions {
		if string(name) == a {
			return a
		}
	}
	return ""
}

// token skips JSON whitespace in b; ok reports that c follows, rest is
// what follows c.
func token(b []byte, c byte) (rest []byte, ok bool) {
	b = bytes.TrimLeft(b, " \t\r\n")
	if len(b) == 0 || b[0] != c {
		return nil, false
	}
	return b[1:], true
}

// ReadableBody reports whether a body with these Content-Type and
// Content-Encoding headers is JSON or NDJSON the classifier reads; the
// connector marks a non-empty body that is not readable opaque (Ruling G14).
func ReadableBody(contentType, contentEncoding string) bool {
	if contentEncoding != "" && !strings.EqualFold(contentEncoding, "identity") {
		return false
	}
	t, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	switch t {
	case "application/json", "application/x-ndjson", "application/vnd.elasticsearch+json", "application/vnd.elasticsearch+x-ndjson":
		return true
	}
	return false
}
