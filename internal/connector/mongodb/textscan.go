package mongodb

import (
	"bytes"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"
)

// textScan walks a command document before it becomes a text. Keys and text
// values must be valid UTF-8: Extended JSON renders invalid bytes as U+FFFD,
// so two commands would share one text and one approval. n sums a lower
// bound of the relaxed Extended JSON length of every element (escaped
// strings, the shortest form of each other type, punctuation), so a text over
// the limit is refused before it is built.
type textScan struct{ n int }

// minText is the shortest relaxed Extended JSON of a value beyond the
// strings and documents it holds (counted by text and doc).
var minText = map[bsoncore.Type]int{
	bsoncore.TypeDouble:        3,  // 1.0
	bsoncore.TypeInt32:         1,  // 1
	bsoncore.TypeInt64:         1,  // 1
	bsoncore.TypeBoolean:       4,  // true
	bsoncore.TypeNull:          4,  // null
	bsoncore.TypeUndefined:     19, // {"$undefined":true}
	bsoncore.TypeMinKey:        13, // {"$minKey":1}
	bsoncore.TypeMaxKey:        13, // {"$maxKey":1}
	bsoncore.TypeObjectID:      35, // {"$oid":"<24 hex>"}
	bsoncore.TypeDateTime:      29, // {"$date":{"$numberLong":"0"}}
	bsoncore.TypeDecimal128:    22, // {"$numberDecimal":"0"}
	bsoncore.TypeTimestamp:     28, // {"$timestamp":{"t":0,"i":0}}
	bsoncore.TypeBinary:        40, // {"$binary":{"base64":"","subType":"00"}}
	bsoncore.TypeRegex:         46, // {"$regularExpression":{"pattern":,"options":}}
	bsoncore.TypeJavaScript:    10, // {"$code":}
	bsoncore.TypeSymbol:        12, // {"$symbol":}
	bsoncore.TypeCodeWithScope: 20, // {"$code":,"$scope":}
	bsoncore.TypeDBPointer:     68, // {"$dbPointer":{"$ref":"","$id":{"$oid":"<24 hex>"}}}
}

// doc scans a document or array: braces, keys and ':' (documents only), one
// ',' between elements.
func (s *textScan) doc(d []byte, array bool) bool {
	if len(d) < 5 {
		return false
	}
	s.n += 2
	n := 0
	for rest := d[4 : len(d)-1]; len(rest) > 0; n++ {
		e, r, ok := bsoncore.ReadElement(rest)
		if !ok || !s.key(e.KeyBytes(), array) || !s.value(e.Value()) {
			return false
		}
		rest = r
	}
	s.n += max(n-1, 0)
	return true
}

// key scans a document key and its ':'; array keys are not in the text.
func (s *textScan) key(k []byte, array bool) bool {
	if array {
		return true
	}
	s.n++
	return s.text(k)
}

// value scans one value: its shortest form plus the strings and documents
// it holds.
func (s *textScan) value(v bsoncore.Value) bool {
	s.n += minText[v.Type]
	b := v.Data
	switch v.Type {
	case bsoncore.TypeEmbeddedDocument, bsoncore.TypeArray:
		return s.doc(b, v.Type == bsoncore.TypeArray)
	case bsoncore.TypeString, bsoncore.TypeJavaScript, bsoncore.TypeSymbol:
		return len(b) >= 5 && s.text(b[4:len(b)-1])
	case bsoncore.TypeBinary:
		s.n += 4 * ((max(len(b)-5-4, 0) + 2) / 3) // base64, less an old-binary length
		return true
	}
	return s.special(v.Type, b)
}

// special scans the text parts of DBPointer, regex and code with scope.
func (s *textScan) special(t bsoncore.Type, b []byte) bool {
	switch t {
	case bsoncore.TypeDBPointer: // the namespace is written unescaped
		s.n += max(len(b)-4-1-12, 0)
		return len(b) >= 17 && utf8.Valid(b[4:len(b)-13])
	case bsoncore.TypeRegex:
		i := bytes.IndexByte(b, 0)
		return i >= 0 && len(b) > i+1 && s.text(b[:i]) && s.text(b[i+1:len(b)-1])
	case bsoncore.TypeCodeWithScope:
		return len(b) >= 8 && s.code(b)
	}
	return true
}

// code scans the code and scope of a code-with-scope value.
func (s *textScan) code(b []byte) bool {
	n := int(i32(b[4:]))
	return n >= 1 && 8+n <= len(b) && s.text(b[8:7+n]) && s.doc(b[8+n:], false)
}

// text checks b and adds its length as a quoted JSON string.
func (s *textScan) text(b []byte) bool {
	s.n += len(b) + 2
	for _, c := range b {
		switch {
		case c == '"' || c == '\\' || c == '\b' || c == '\t' || c == '\n' || c == '\f' || c == '\r':
			s.n++
		case c < 0x20:
			s.n += 5
		}
	}
	return utf8.Valid(b)
}
