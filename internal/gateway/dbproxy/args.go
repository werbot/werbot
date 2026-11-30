package dbproxy

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/cedar-policy/cedar-go"
)

// MaxArgsDepth bounds the nesting of the arguments of a tool call: the
// arguments object is depth 1.
const MaxArgsDepth = 8

var (
	errArgsDepth  = errors.New("arguments are nested too deeply")
	errArgsObject = errors.New("arguments must be a JSON object")
)

// ArgsToCedar converts the arguments of a tool call to the Cedar record of
// context.args: an object is a Record, an array a Set, a number whose value
// is an integer that fits int64 a Long however it is spelled (1000, 1e3,
// 1000.0) and any other number a String of its text, a string a String, true
// and false Booleans and null the String "null": a rule on an argument
// matches every spelling of its value (Ruling T2-a).
// Absent or null arguments are the empty record; anything else than one
// object, nesting past MaxArgsDepth, a duplicate name or invalid UTF-8 is an
// error. The caller checks the JSON strictly (case-folded names) before.
func ArgsToCedar(raw json.RawMessage) (cedar.Record, error) {
	if len(raw) == 0 {
		return cedar.Record{}, nil
	}
	d := jsontext.NewDecoder(bytes.NewReader(raw))
	var r cedar.Record
	switch d.PeekKind() {
	case 'n':
		if _, err := d.ReadToken(); err != nil {
			return cedar.Record{}, err
		}
	case '{':
		v, err := argsValue(d, 1)
		if err != nil {
			return cedar.Record{}, err
		}
		r = v.(cedar.Record)
	default:
		return cedar.Record{}, errArgsObject
	}
	if _, err := d.ReadToken(); !errors.Is(err, io.EOF) {
		return cedar.Record{}, errors.New("arguments: data after the object")
	}
	return r, nil
}

// argsValue reads the next value of d, at depth, as a Cedar value.
func argsValue(d *jsontext.Decoder, depth int) (cedar.Value, error) {
	tok, err := d.ReadToken()
	if err != nil {
		return nil, err
	}
	switch tok.Kind() {
	case '{', '[':
		if depth > MaxArgsDepth {
			return nil, errArgsDepth
		}
		if tok.Kind() == '{' {
			return argsObject(d, depth)
		}
		return argsArray(d, depth)
	case '0':
		if n, ok := integral(tok.String()); ok {
			return cedar.Long(n), nil
		}
	case 't', 'f':
		return cedar.Boolean(tok.Kind() == 't'), nil
	}
	// a string's value; the text of any other number, or null
	return cedar.String(tok.String()), nil
}

// maxLongDigits is the most decimal digits of an int64.
const maxLongDigits = 19

// integral is the value of the JSON number num when it is an integer that
// fits int64, exactly: the digits of its mantissa shifted by its exponent,
// never through a float. An exponent past maxLongDigits is out of range
// before any digit is built.
func integral(num string) (int64, bool) {
	if n, err := strconv.ParseInt(num, 10, 64); err == nil {
		return n, true
	}
	exp := 0
	if i := strings.IndexAny(num, "eE"); i >= 0 {
		e, err := strconv.Atoi(num[i+1:])
		if err != nil {
			return 0, false
		}
		num, exp = num[:i], e
	}
	sign := ""
	if rest, ok := strings.CutPrefix(num, "-"); ok {
		sign, num = "-", rest
	}
	whole, frac, _ := strings.Cut(num, ".")
	digits := strings.TrimLeft(whole+frac, "0")
	trimmed := strings.TrimRight(digits, "0")
	exp += len(digits) - len(trimmed) - len(frac)
	switch {
	case trimmed == "":
		return 0, true
	case exp < 0 || len(trimmed) > maxLongDigits-exp:
		return 0, false
	}
	n, err := strconv.ParseInt(sign+trimmed+strings.Repeat("0", exp), 10, 64)
	return n, err == nil
}

// argsObject reads the members of an object whose '{' is read, at depth.
func argsObject(d *jsontext.Decoder, depth int) (cedar.Value, error) {
	m := cedar.RecordMap{}
	for d.PeekKind() != '}' {
		tok, err := d.ReadToken()
		if err != nil {
			return nil, err
		}
		name := cedar.String(tok.String()) // before the next read voids tok
		v, err := argsValue(d, depth+1)
		if err != nil {
			return nil, err
		}
		m[name] = v
	}
	if _, err := d.ReadToken(); err != nil {
		return nil, err
	}
	return cedar.NewRecord(m), nil
}

// argsArray reads the elements of an array whose '[' is read, at depth.
func argsArray(d *jsontext.Decoder, depth int) (cedar.Value, error) {
	var vs []cedar.Value
	for d.PeekKind() != ']' {
		v, err := argsValue(d, depth+1)
		if err != nil {
			return nil, err
		}
		vs = append(vs, v)
	}
	if _, err := d.ReadToken(); err != nil {
		return nil, err
	}
	return cedar.NewSet(vs...), nil
}
