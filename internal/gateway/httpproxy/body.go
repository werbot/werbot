package httpproxy

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"mime"
	"net/http"
	"strings"
)

// MaxPolicyBody bounds the request body read for a body rule or an approval;
// any other body streams to the upstream.
const MaxPolicyBody = 1 << 20

// readBody reads the whole body of r and leaves r with exactly those bytes
// and nothing after them (no trailers), so what is checked is what goes out;
// a repeated call reads them again. Past MaxPolicyBody it is errBodyTooLarge.
func readBody(r *http.Request) ([]byte, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	if r.ContentLength > MaxPolicyBody {
		return nil, errBodyTooLarge
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, MaxPolicyBody+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxPolicyBody {
		return nil, errBodyTooLarge
	}
	r.Body, r.ContentLength, r.TransferEncoding, r.Trailer = io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil, nil
	r.Header.Del("Expect") // the body is read: the client has had its 100 Continue
	return b, nil
}

// bodyField is the string value of the top-level key field of the JSON body
// b sent with the headers h. ok is false whenever another parser could read
// another value: a type that is not JSON in UTF-8, a content encoding, a body
// that is not one JSON object, a repeated key, a key that differs only in
// letter case, or a value that is not a string.
func bodyField(h http.Header, b []byte, field string) (value string, ok bool) {
	var doc map[string]jsontext.Value
	if !plainJSON(h) || json.Unmarshal(b, &doc) != nil { // v2 refuses repeated keys and bad UTF-8
		return "", false
	}
	for k := range doc {
		if k != field && strings.EqualFold(k, field) {
			return "", false
		}
	}
	if doc[field].Kind() != jsontext.KindString {
		return "", false
	}
	return value, json.Unmarshal(doc[field], &value) == nil
}

// plainJSON reports headers of a JSON body in UTF-8 without an encoding.
func plainJSON(h http.Header) bool {
	mt, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	charset := params["charset"]
	return err == nil && isJSON(mt) && len(h["Content-Encoding"]) == 0 && (charset == "" || strings.EqualFold(charset, "utf-8"))
}
