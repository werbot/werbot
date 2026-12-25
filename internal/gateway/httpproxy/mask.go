package httpproxy

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"
	"slices"
)

// Masked replaces a value MaskJSON masks, and a body it cannot read.
const Masked = `"` + masked + `"`

// errSecretJSON is JSON that ends before its end or breaks after a field of
// paths: it cannot be read, but it may hold secret fields.
var errSecretJSON = errors.New("httpproxy: broken JSON with secret fields")

// utf8BOM may stand before a JSON body although no JSON text has it.
var utf8BOM = []byte("\ufeff")

// maskPaths are field paths of a preset (mask_json) split at the dots.
type maskPaths [][][]byte

func splitPaths(paths []string) maskPaths {
	out := make(maskPaths, len(paths))
	for i, p := range paths {
		out[i] = bytes.Split([]byte(p), []byte("."))
	}
	return out
}

// match reports whether a path names the value at the place at: the keys that
// lead to it, "*" for an element of an array. A path is the whole place, one
// that starts with "**" its end; "*" is any key or element. Letter case does
// not count: a decoder may ignore it too.
func (ps maskPaths) match(at [][]byte) bool {
	for _, p := range ps {
		tail := at
		if string(p[0]) == "**" {
			p = p[1:]
			tail = at[max(0, len(at)-len(p)):]
		}
		if len(p) == len(tail) && samePlace(p, tail) {
			return true
		}
	}
	return false
}

func samePlace(path, at [][]byte) bool {
	for i := len(path) - 1; i >= 0; i-- { // the last key differs most often
		if string(path[i]) != "*" && !bytes.EqualFold(path[i], at[i]) {
			return false
		}
	}
	return true
}

// MaskJSON is the JSON body with the value of every field that paths name
// replaced by Masked and everything else as it is, byte for byte. A body
// may hold several JSON values one after another (ndjson); one that is not JSON
// is Masked as a whole. Without paths it is body.
func MaskJSON(body []byte, paths []string) []byte {
	if len(paths) == 0 {
		return body
	}
	out, err := rewriteJSON(body, splitPaths(paths), nil)
	if err != nil {
		return []byte(Masked)
	}
	return out
}

// maskText is the text b masked by paths and mask (nil: by paths only). Text
// that is JSON is masked as JSON, and is Masked as a whole when it is cut off or
// breaks after a field of paths; any other text has no fields to find, so only
// mask sees it.
func maskText(b []byte, paths maskPaths, mask func([]byte) []byte) []byte {
	if first := bytes.TrimLeft(bytes.TrimPrefix(b, utf8BOM), " \t\r\n"); len(first) > 0 && (first[0] == '{' || first[0] == '[') {
		out, err := rewriteJSON(b, paths, mask)
		if err == nil {
			return out
		}
		if errors.Is(err, errSecretJSON) {
			return []byte(Masked)
		}
	}
	if mask == nil {
		return b
	}
	return mask(b)
}

// rewriteJSON is the JSON values of b with the fields of paths replaced by
// Masked and every other key, string and number passed through mask (nil: none).
// The rest of b, separators included, is copied; a byte order mark is not.
//
// ponytail: mask runs once per key and value (about 0.6 ms for 16 KiB); if
// agents' answers get too slow, run it once over all of them joined first.
func rewriteJSON(b []byte, paths maskPaths, mask func([]byte) []byte) ([]byte, error) {
	b = bytes.TrimPrefix(b, utf8BOM)
	r := &jsonRewriter{src: b, paths: paths, mask: mask, dec: jsontext.NewDecoder(bytes.NewBuffer(b),
		jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))}
	for {
		err := r.next()
		if errors.Is(err, io.EOF) {
			return r.result()
		}
		if err != nil && (r.found || errors.Is(err, io.ErrUnexpectedEOF)) {
			return nil, errSecretJSON
		}
		if err != nil {
			return nil, err
		}
	}
}

// jsonRewriter copies src to out with values replaced.
type jsonRewriter struct {
	src   []byte
	dec   *jsontext.Decoder // reads src
	paths maskPaths
	mask  func([]byte) []byte
	at    [][]byte // the place of the value being read
	found bool     // a path named a value
	out   []byte
	done  int // the bytes of src that are in out or were replaced
}

// next reads one name, one value or one bracket.
func (r *jsonRewriter) next() error {
	depth := r.dec.StackDepth()
	in, n := r.dec.StackIndex(depth)
	switch kind := r.dec.PeekKind(); {
	case kind == '}' || kind == ']':
		_, err := r.dec.ReadToken()
		return err
	case in == '{' && n%2 == 0:
		return r.name(depth)
	case depth == 0: // the last value may have left its place behind
		r.at = r.at[:0]
	case in == '[':
		r.at = append(r.at[:depth-1], []byte("*"))
	}
	return r.value()
}

// name reads the name of an object member; its value comes next.
func (r *jsonRewriter) name(depth int) error {
	v, err := r.dec.ReadValue()
	if err != nil {
		return err
	}
	name := unquoted(v)
	r.at = append(r.at[:depth-1], name)
	if r.mask != nil {
		if got := r.mask(name); !bytes.Equal(got, name) {
			r.replace(v, quoted(got))
		}
	}
	return nil
}

// value reads the value at r.at: whole when a path names it or it holds no
// others, else only its opening bracket.
func (r *jsonRewriter) value() error {
	named := len(r.at) > 0 && r.paths.match(r.at)
	r.found = r.found || named
	if kind := r.dec.PeekKind(); !named && (kind == '{' || kind == '[') {
		_, err := r.dec.ReadToken()
		return err
	}
	v, err := r.dec.ReadValue()
	switch {
	case err != nil:
		return err
	case named:
		r.replace(v, []byte(Masked))
	case r.mask != nil:
		r.scalar(v)
	}
	return nil
}

// scalar passes the string or number v through mask behind its key: a value
// of a key named password is masked as it is in "password=…" of a text.
func (r *jsonRewriter) scalar(v jsontext.Value) {
	text := []byte(v)
	switch v.Kind() {
	case '"':
		text = unquoted(v)
	case '0':
	default:
		return
	}
	var key []byte
	if len(r.at) > 0 {
		key = slices.Concat(r.at[len(r.at)-1], []byte("="))
	}
	line := slices.Concat(key, text)
	got := r.mask(line)
	if bytes.Equal(got, line) {
		return
	}
	value, ok := bytes.CutPrefix(got, key)
	if !ok { // the key itself was masked: name replaced it
		value = r.mask(text)
	}
	r.replace(v, quoted(value))
}

// replace puts with in the place of v, the value read last.
func (r *jsonRewriter) replace(v jsontext.Value, with []byte) {
	end := int(r.dec.InputOffset())
	r.out = append(append(r.out, r.src[r.done:end-len(v)]...), with...)
	r.done = end
}

// result is the copy once src is read; a src without a value is not JSON.
func (r *jsonRewriter) result() ([]byte, error) {
	if _, n := r.dec.StackIndex(0); n == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	if r.done == 0 {
		return r.src, nil
	}
	return append(r.out, r.src[r.done:]...), nil
}

// unquoted is the text of the JSON string v, a part of v when it has no escape.
func unquoted(v jsontext.Value) []byte {
	if bytes.IndexByte(v, '\\') < 0 {
		return v[1 : len(v)-1]
	}
	b, _ := jsontext.AppendUnquote(nil, v) // the decoder checked v; bad UTF-8 is replaced
	return b
}

func quoted(text []byte) []byte {
	b, _ := jsontext.AppendQuote(nil, text) // bad UTF-8 is replaced
	return b
}
