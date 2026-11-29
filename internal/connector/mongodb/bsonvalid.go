package mongodb

import "go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"

// maxDepth is MongoDB's BSON nesting limit (BSONDepth); a top-level
// document is level 1.
const maxDepth = 200

// validDocument reports whether d is exactly one BSON document (no trailing
// bytes) whose elements, nested documents and arrays are valid, at most
// maxDepth levels deep counting from depth. bsoncore's own Validate is
// shallow and accepts trailing bytes; nothing recursive may run on a
// document that did not pass here.
func validDocument(d []byte, depth int) bool {
	if depth > maxDepth || len(d) < 5 || int(i32(d)) != len(d) || d[len(d)-1] != 0 {
		return false
	}
	for rest := d[4 : len(d)-1]; len(rest) > 0; {
		e, r, ok := bsoncore.ReadElement(rest)
		if !ok || !validElement(e, depth) {
			return false
		}
		rest = r
	}
	return true
}

// validElement checks the value of e beyond the lengths ReadElement checked.
func validElement(e bsoncore.Element, depth int) bool {
	v, err := e.ValueErr()
	if err != nil {
		return false
	}
	switch v.Type {
	case bsoncore.TypeEmbeddedDocument, bsoncore.TypeArray:
		return validDocument(v.Data, depth+1)
	case bsoncore.TypeString, bsoncore.TypeJavaScript, bsoncore.TypeSymbol:
		return validString(v.Data)
	case bsoncore.TypeDBPointer:
		return len(v.Data) >= 4+1+12 && validString(v.Data[:len(v.Data)-12])
	case bsoncore.TypeCodeWithScope:
		return validCodeWithScope(v.Data, depth)
	case bsoncore.TypeBoolean:
		return v.Data[0] <= 1
	}
	return true
}

// validString reports whether b is exactly one BSON string: an int32 length
// of at least 1 and a null-terminated body.
func validString(b []byte) bool {
	return len(b) >= 5 && int(i32(b)) == len(b)-4 && b[len(b)-1] == 0
}

// validCodeWithScope checks an int32 total, a string and a scope document,
// the scope one level deeper.
func validCodeWithScope(b []byte, depth int) bool {
	if len(b) < 4+5+5 || int(i32(b)) != len(b) {
		return false
	}
	n := int(i32(b[4:]))
	if n < 1 || n > len(b)-4-4-5 {
		return false
	}
	return validString(b[4:8+n]) && validDocument(b[8+n:], depth+1)
}
