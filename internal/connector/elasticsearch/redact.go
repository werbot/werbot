package elasticsearch

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"
)

// RequestText is the operation text of a request with the escaped
// requestURI and body (FormatRequest): a _bulk body with its index and
// create sources as {}; passwords of a _security body, or of a path API
// cannot read, masked. The gateway and a plan step build their text with
// it. sealed is true for a body masked whole: its text is not the request,
// so no approval may cover it.
func RequestText(method, requestURI string, body []byte) (text string, sealed bool) {
	out := body
	switch api, ok := API(requestURI); {
	case !ok, api == "_security": // an unreadable path is opaque: its passwords are masked too
		out, sealed = redactSecrets(body)
	case api == "_bulk":
		out = BulkText(body)
	}
	return FormatRequest(method, requestURI, out), sealed
}

// secretKeys are the keys whose values a _security body never shows (D §4.4).
var secretKeys = map[string]bool{"password": true, "password_hash": true}

// masked replaces a body whose passwords cannot be found.
var masked = []byte("[masked]")

// redactSecrets is a JSON (or NDJSON) body with the value of every
// password key at any depth replaced by "[masked]", compact, values on
// lines of their own; a body that is not such JSON is "[masked]" whole
// (whole is true).
func redactSecrets(body []byte) (out []byte, whole bool) {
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
		if kind != '{' || n%2 != 0 || !secretKeys[tok.String()] { // not a password key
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
