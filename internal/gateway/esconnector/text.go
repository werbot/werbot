package esconnector

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"strings"

	connes "github.com/werbot/werbot/internal/connector/elasticsearch"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// operation is the Guard's operation of request r with body: the text the
// classifier, the approvers and the querylog read (connes.FormatRequest of
// the escaped path and the query as the database gets them; a _bulk body
// with its index and create sources as {}; passwords of a _security body,
// or of a path the classifier cannot read, masked). It is opaque for a body
// the classifier cannot read (Ruling G14). sealed is true for a body masked
// whole: its path keeps its classes, but its text is not the request, so no
// approval may cover it.
func operation(r *http.Request, body []byte) (op dbproxy.Op, sealed bool) {
	uri := r.URL.EscapedPath()
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		uri += "?" + r.URL.RawQuery
	}
	text, whole := body, false
	switch api, ok := connes.API(uri); {
	case !ok, api == "_security": // an unreadable path is opaque: its passwords are masked too
		text, whole = maskPasswords(body)
	case api == "_bulk":
		text = connes.BulkText(body)
	}
	unreadable := len(body) > 0 && !connes.ReadableBody(contentType(r), strings.Join(r.Header.Values("Content-Encoding"), ", "))
	return dbproxy.Op{Kind: "request", Text: connes.FormatRequest(r.Method, uri, text), Opaque: unreadable}, unreadable || whole
}

// contentType is the request's one Content-Type; "" (unreadable) for none
// or more than one.
func contentType(r *http.Request) string {
	if v := r.Header.Values("Content-Type"); len(v) == 1 {
		return v[0]
	}
	return ""
}

// passwordKeys are the keys whose values a _security body never shows (D §4.4).
var passwordKeys = map[string]bool{"password": true, "password_hash": true}

// masked replaces a body whose passwords cannot be found.
var masked = []byte("[masked]")

// maskPasswords is a JSON (or NDJSON) body with the value of every
// password key at any depth replaced by "[masked]", compact, values on
// lines of their own; a body that is not such JSON is "[masked]" whole
// (whole is true).
func maskPasswords(body []byte) (out []byte, whole bool) {
	if len(body) == 0 {
		return body, false
	}
	var b bytes.Buffer
	if copyMasked(jsontext.NewDecoder(bytes.NewReader(body)), jsontext.NewEncoder(&b)) != nil {
		return masked, true
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), false
}

// copyMasked copies the JSON values of dec to enc, the value of a password
// key as "[masked]".
func copyMasked(dec *jsontext.Decoder, enc *jsontext.Encoder) error {
	for {
		kind, n := dec.StackIndex(dec.StackDepth())
		tok, err := dec.ReadToken()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := enc.WriteToken(tok); err != nil {
			return err
		}
		if kind != '{' || n%2 != 0 || !passwordKeys[tok.String()] { // not a password key
			continue
		}
		if _, err := dec.ReadValue(); err != nil {
			return err
		}
		if err := enc.WriteToken(jsontext.String("[masked]")); err != nil {
			return err
		}
	}
}
