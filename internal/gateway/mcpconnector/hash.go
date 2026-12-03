package mcpconnector

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

// ToolHash is the pin hash of a tool: SHA-256 of description, 0x00 and the
// canonical JSON of inputSchema; with annotations (non-nil only when the
// resource trusts them) also 0x00 and their canonical JSON. Canonical JSON
// has the keys of every object sorted, no insignificant whitespace, numbers
// as their JSON text and strings escaped by encoding/json without HTML
// escaping, so key order and spacing never change a hash.
func ToolHash(description string, inputSchema, annotations json.RawMessage) ([32]byte, error) {
	schema, err := canonical(inputSchema)
	if err != nil {
		return [32]byte{}, err
	}
	h := sha256.New()
	h.Write([]byte(description))
	h.Write([]byte{0})
	h.Write(schema)
	if annotations != nil {
		a, err := canonical(annotations)
		if err != nil {
			return [32]byte{}, err
		}
		h.Write([]byte{0})
		h.Write(a)
	}
	return [32]byte(h.Sum(nil)), nil
}

// errSchema is a value two different texts of which could share a hash.
var errSchema = errors.New("mcp: invalid JSON: bad UTF-8 or a key repeated in an object")

// canonical is the canonical JSON of one JSON value. Invalid UTF-8 and a key
// repeated in any object are refused: decoding would replace the one and
// drop all but the last of the other, so two texts would share a hash.
func canonical(raw json.RawMessage) ([]byte, error) {
	if !utf8.Valid(raw) {
		return nil, errSchema
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := decodeStrict(dec, 1)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("mcp: trailing data after the JSON value")
	}
	return encodeJSON(v)
}

// encodeJSON is v as JSON: object keys sorted, no insignificant whitespace,
// json.Number as its text and strings without HTML escaping.
func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// decodeStrict decodes the next value of dec (numbers as json.Number),
// refusing a key repeated in an object and nesting deeper than maxDepth.
func decodeStrict(dec *json.Decoder, depth int) (any, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	d, ok := t.(json.Delim)
	if !ok {
		return t, nil
	}
	if depth > maxDepth {
		return nil, errParse
	}
	if d == '[' {
		a := []any{}
		for dec.More() {
			v, err := decodeStrict(dec, depth+1)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		}
		_, err := dec.Token()
		return a, err
	}
	return decodeObject(dec, depth)
}

// decodeObject decodes the members of an object whose '{' dec has read.
func decodeObject(dec *json.Decoder, depth int) (any, error) {
	m := map[string]any{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, _ := t.(string)
		if _, dup := m[k]; dup {
			return nil, errSchema
		}
		if m[k], err = decodeStrict(dec, depth+1); err != nil {
			return nil, err
		}
	}
	_, err := dec.Token()
	return m, err
}
