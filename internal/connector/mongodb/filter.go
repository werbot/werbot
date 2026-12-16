package mongodb

import (
	"bytes"
	"errors"
	"strconv"
	"sync"
	"unsafe"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"
)

// MaxFilterDepth is the nesting of a document FilterDoc walks, a top-level
// document being level 1: the bound of the validation (maxDepth), so every
// document ReadMessage accepts is walked; anything deeper is an error.
const MaxFilterDepth = maxDepth

var (
	errFilterDepth     = errors.New("mongodb: document nested too deep to filter")
	errFilterMalformed = errors.New("mongodb: malformed document")
	errFilterTooLarge  = errors.New("mongodb: filtered document over MaxMessage")
)

// numBufs holds the buffers of the decimal text of numbers: an unchanged
// document costs no allocation.
var numBufs = sync.Pool{New: func() any { return new([64]byte) }}

// FilterDoc returns the BSON document doc with every value passed through
// cell as cell(field, v), at most MaxFilterDepth levels deep; the elements
// of an array take the array's field name. Strings, JavaScript and symbols
// go by their text and are re-encoded in their type when cell changes them;
// int32, int64, double and decimal128 go by their decimal text, every other
// value by its raw bytes, and either becomes null when cell changes it, so
// no value passes unchecked. "Changes" is !bytes.Equal. An unchanged doc is
// returned as the same slice, without allocation (decimal128 aside). v is
// valid only during the call and cell never writes to it; field shares the
// memory of doc. A malformed doc, a deeper one, an error of cell and a
// result over MaxMessage are errors.
func FilterDoc(doc []byte, cell func(field string, v []byte) ([]byte, error)) ([]byte, error) {
	num := numBufs.Get().(*[64]byte)
	defer numBufs.Put(num)
	f := filter{cell: cell, num: num[:0]}
	out, _, err := f.doc(doc, "", false, 1)
	return out, err
}

type filter struct {
	cell func(field string, v []byte) ([]byte, error)
	num  []byte
}

// doc filters the document (an array when array) d at level depth: d itself
// and false when nothing changed.
func (f *filter) doc(d []byte, field string, array bool, depth int) ([]byte, bool, error) {
	if err := framed(d, depth); err != nil {
		return nil, false, err
	}
	var out []byte // nil until a value changes
	for at := 4; at < len(d)-1; {
		e, _, ok := bsoncore.ReadElement(d[at : len(d)-1])
		if !ok {
			return nil, false, errFilterMalformed
		}
		t, v, changed, err := f.element(e, name(e, field, array), depth)
		if err != nil {
			return nil, false, err
		}
		switch {
		case changed:
			if out == nil {
				out = append(make([]byte, 0, len(d)+len(v)), d[:at]...)
			}
			out = appendElement(out, t, e.KeyBytes(), v)
		case out != nil:
			out = append(out, e...)
		}
		at += len(e)
	}
	if out == nil {
		return d, false, nil
	}
	if out = append(out, 0); len(out) > MaxMessage {
		return nil, false, errFilterTooLarge
	}
	le.PutUint32(out, uint32(len(out))) //nolint:gosec // ≤ MaxMessage
	return out, true, nil
}

// framed checks the depth of d and its length and terminator.
func framed(d []byte, depth int) error {
	if depth > MaxFilterDepth {
		return errFilterDepth
	}
	if len(d) < 5 || int(i32(d)) != len(d) || d[len(d)-1] != 0 {
		return errFilterMalformed
	}
	return nil
}

// name is the field cell sees for e: its key, the array's field in an array.
func name(e bsoncore.Element, field string, array bool) string {
	if array {
		return field
	}
	k := e.KeyBytes()
	return unsafe.String(unsafe.SliceData(k), len(k)) //nolint:gosec // doc outlives the walk and is never written
}

// element filters the value of e: its type and the new value (a text for
// strings) when changed.
func (f *filter) element(e bsoncore.Element, field string, depth int) (bsoncore.Type, []byte, bool, error) {
	v, err := e.ValueErr()
	if err != nil {
		return 0, nil, false, errFilterMalformed
	}
	switch v.Type {
	case bsoncore.TypeEmbeddedDocument, bsoncore.TypeArray:
		d, changed, err := f.doc(v.Data, field, v.Type == bsoncore.TypeArray, depth+1)
		return v.Type, d, changed, err
	case bsoncore.TypeString, bsoncore.TypeJavaScript, bsoncore.TypeSymbol:
		if !validString(v.Data) {
			return 0, nil, false, errFilterMalformed
		}
		text := v.Data[4 : len(v.Data)-1]
		out, err := f.cell(field, text)
		return v.Type, out, err == nil && !bytes.Equal(out, text), err
	}
	in := f.text(v)
	out, err := f.cell(field, in)
	return bsoncore.TypeNull, nil, err == nil && !bytes.Equal(out, in), err
}

// text is what cell sees of a value that is neither a string nor a
// document: the decimal text of a number, the raw bytes of anything else.
func (f *filter) text(v bsoncore.Value) []byte {
	switch v.Type {
	case bsoncore.TypeInt32:
		return strconv.AppendInt(f.num[:0], int64(v.Int32()), 10)
	case bsoncore.TypeInt64:
		return strconv.AppendInt(f.num[:0], v.Int64(), 10)
	case bsoncore.TypeDouble:
		return strconv.AppendFloat(f.num[:0], v.Double(), 'f', -1, 64)
	case bsoncore.TypeDecimal128:
		return append(f.num[:0], bson.NewDecimal128(v.Decimal128()).String()...)
	}
	return v.Data
}

// appendElement appends an element of type t, key and value v; a string
// type takes the text v.
func appendElement(dst []byte, t bsoncore.Type, key, v []byte) []byte {
	dst = append(append(append(dst, byte(t)), key...), 0)
	if t != bsoncore.TypeString && t != bsoncore.TypeJavaScript && t != bsoncore.TypeSymbol {
		return append(dst, v...)
	}
	dst = le.AppendUint32(dst, uint32(len(v)+1)) //nolint:gosec // the document is checked against MaxMessage
	return append(append(dst, v...), 0)
}
