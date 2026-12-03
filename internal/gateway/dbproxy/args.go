package dbproxy

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"

	"github.com/cedar-policy/cedar-go"
)

// MaxArgsDepth bounds the nesting of the arguments of a tool call: the
// arguments object is depth 1.
const MaxArgsDepth = 8

var (
	errArgsDepth  = errors.New("arguments are nested too deeply")
	errArgsObject = errors.New("arguments must be a JSON object")
)

// argsReader converts one arguments object. src is the object read once:
// its strings without escapes and its numbers are substrings of it. Per
// depth it keeps the map of the object and the values of the array being
// read: NewRecord and NewSet copy them, so the next conversion reuses them.
// A cleared map keeps the capacity of the most members it held (peaks), and
// NewRecord clones it whole: a map that held more than maxReusedMembers or
// twice the members of this object is dropped. readers pools it.
type argsReader struct {
	d     *jsontext.Decoder
	src   string
	maps  [MaxArgsDepth + 1]cedar.RecordMap
	peaks [MaxArgsDepth + 1]int
	sets  [MaxArgsDepth + 1][]cedar.Value
}

// maxReusedMembers is the most members of an object map argsReader reuses.
const maxReusedMembers = 64

var readers = sync.Pool{New: func() any { return &argsReader{d: jsontext.NewDecoder(new(bytes.Buffer))} }}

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
	a := readers.Get().(*argsReader)
	defer readers.Put(a)
	return a.convert(raw)
}

// convert converts raw, which is not empty, as ArgsToCedar.
func (a *argsReader) convert(raw json.RawMessage) (cedar.Record, error) {
	d := a.d
	d.Reset(bytes.NewBuffer(raw)) // parses raw in place: offsets index src
	a.src = string(raw)
	defer func() { a.src = "" }()
	var r cedar.Record
	switch d.PeekKind() {
	case 'n':
		if _, err := d.ReadToken(); err != nil {
			return cedar.Record{}, err
		}
	case '{':
		v, err := a.value(1)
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

// value reads the next value, at depth, as a Cedar value.
func (a *argsReader) value(depth int) (cedar.Value, error) {
	switch k := a.d.PeekKind(); k {
	case '"', '0':
		return a.scalar(k == '0')
	case '{', '[':
		if depth > MaxArgsDepth {
			return nil, errArgsDepth
		}
		if _, err := a.d.ReadToken(); err != nil {
			return nil, err
		}
		if k == '{' {
			return a.object(depth)
		}
		return a.array(depth)
	}
	tok, err := a.d.ReadToken()
	if err != nil {
		return nil, err
	}
	if k := tok.Kind(); k == 't' || k == 'f' {
		return cedar.Boolean(k == 't'), nil
	}
	return cedar.String("null"), nil
}

// scalar reads the next string, as a String of its value, or number, as a
// Long when integral and else a String of its text.
func (a *argsReader) scalar(number bool) (cedar.Value, error) {
	s, err := a.text()
	if err != nil {
		return nil, err
	}
	if !number {
		return cedar.String(s), nil
	}
	if n, ok := integral(s); ok {
		return cedar.Long(n), nil
	}
	return cedar.String(s), nil
}

// text reads the next string, as its value, or number, as its text: a
// substring of src unless the string has escapes.
func (a *argsReader) text() (string, error) {
	v, err := a.d.ReadValue()
	if err != nil {
		return "", err
	}
	end := int(a.d.InputOffset())
	start := end - len(v)
	switch {
	case v[0] != '"':
		return a.src[start:end], nil
	case bytes.IndexByte(v, '\\') < 0:
		return a.src[start+1 : end-1], nil
	}
	b, err := jsontext.AppendUnquote(nil, v)
	return string(b), err
}

// maxLongDigits is the most decimal digits of an int64.
const maxLongDigits = 19

// integral is the value of the JSON number num when it is an integer that
// fits int64, exactly: the digits of its mantissa shifted by its exponent,
// never through a float. An exponent past maxLongDigits is out of range
// before any digit is built.
func integral(num string) (int64, bool) {
	if !strings.ContainsAny(num, ".eE") {
		n, err := strconv.ParseInt(num, 10, 64)
		return n, err == nil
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

// object reads the members of an object whose '{' is read, at depth.
func (a *argsReader) object(depth int) (cedar.Value, error) {
	m := a.maps[depth]
	if m == nil {
		m = cedar.RecordMap{}
		a.maps[depth] = m
	}
	clear(m) // members of an earlier object, or of a failed conversion
	for a.d.PeekKind() != '}' {
		name, err := a.text()
		if err != nil {
			return nil, err
		}
		v, err := a.value(depth + 1)
		if err != nil {
			return nil, err
		}
		m[cedar.String(name)] = v
	}
	if n := len(m); n > maxReusedMembers || 2*n < a.peaks[depth] {
		a.maps[depth], a.peaks[depth] = nil, 0
	} else {
		a.peaks[depth] = max(a.peaks[depth], n)
	}
	if _, err := a.d.ReadToken(); err != nil {
		return nil, err
	}
	return cedar.NewRecord(m), nil
}

// array reads the elements of an array whose '[' is read, at depth.
func (a *argsReader) array(depth int) (cedar.Value, error) {
	vs := a.sets[depth][:0]
	for a.d.PeekKind() != ']' {
		v, err := a.value(depth + 1)
		if err != nil {
			return nil, err
		}
		vs = append(vs, v)
	}
	a.sets[depth] = vs
	if _, err := a.d.ReadToken(); err != nil {
		return nil, err
	}
	return cedar.NewSet(vs...), nil
}
