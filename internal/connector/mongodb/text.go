package mongodb

import (
	"bytes"
	"errors"
	"strconv"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"

	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// masked replaces the value of every string pwd field.
const masked = "[masked]"

// maxTextBSON bounds the command document a text is built from: its relaxed
// Extended JSON is never shorter than about half of it, so a larger one is
// over sqlclass.MaxText and opaque anyway.
const maxTextBSON = 2 * sqlclass.MaxText

// ErrTextTooLarge is a command whose text exceeds sqlclass.MaxText: the
// caller treats it as opaque.
var ErrTextTooLarge = errors.New("mongodb: command text too large")

var (
	errMalformed = errors.New("mongodb: malformed document")
	errUTF8      = errors.New("mongodb: invalid UTF-8 in command")
	pwdKey       = []byte("pwd\x00")
)

// dropped are the session and API fields left out of a command text, so the
// text of a retried command stays the same.
func dropped(key string) bool {
	switch key {
	case "lsid", "txnNumber", "$clusterTime", "$readPreference", "autocommit", "startTransaction",
		"apiVersion", "apiStrict", "apiDeprecationErrors":
		return true
	}
	return false
}

// CommandText is the operation text of m: its command as relaxed Extended
// JSON in key order, kind-1 sections appended as arrays, documents (body
// array or sequence) as their count, session and API fields removed and
// every string pwd value masked. m comes from ReadMessage. A text over
// sqlclass.MaxText is ErrTextTooLarge, found before the text is built from
// more than maxTextBSON bytes; invalid UTF-8 is an error, since Extended
// JSON would render it as U+FFFD and two commands would share one text.
func CommandText(m Message) (string, error) {
	start, dst := bsoncore.AppendDocumentStart(make([]byte, 0, min(len(m.Body), maxTextBSON)+64))
	dst, err := appendFields(dst, m.Body, true)
	if err == nil {
		dst, err = appendSequences(dst, m.Seqs)
	}
	if err != nil {
		return "", err
	}
	if dst, _ = bsoncore.AppendDocumentEnd(dst, start); len(dst) > maxTextBSON {
		return "", ErrTextTooLarge
	}
	var scan textScan
	if !scan.doc(dst, false) {
		return "", errUTF8
	}
	if scan.n > sqlclass.MaxText {
		return "", ErrTextTooLarge
	}
	out, err := bson.MarshalExtJSON(bson.Raw(dst), false, false)
	if err == nil && len(out) > sqlclass.MaxText {
		err = ErrTextTooLarge
	}
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// appendSequences appends the kind-1 sections as arrays, documents as its
// count.
func appendSequences(dst []byte, seqs []Sequence) ([]byte, error) {
	for _, s := range seqs {
		if s.ID == "documents" {
			dst = bsoncore.AppendInt32Element(dst, s.ID, int32(len(s.Docs))) //nolint:gosec // ≤ maxDocuments
			continue
		}
		var a int32
		a, dst = bsoncore.AppendArrayElementStart(dst, s.ID)
		for i, d := range s.Docs {
			var o int32
			var err error
			o, dst = bsoncore.AppendDocumentElementStart(dst, strconv.Itoa(i))
			if dst, err = appendFields(dst, d, false); err != nil {
				return nil, err
			}
			dst, _ = bsoncore.AppendDocumentEnd(dst, o)
		}
		dst, _ = bsoncore.AppendArrayEnd(dst, a)
	}
	return dst, nil
}

// appendFields appends the elements of doc to dst: string pwd masked at any depth;
// at the top level session fields dropped and a documents array counted.
func appendFields(dst, doc []byte, top bool) ([]byte, error) {
	if len(doc) < 5 || int(i32(doc)) != len(doc) || doc[len(doc)-1] != 0 {
		return nil, errMalformed
	}
	for rest := doc[4 : len(doc)-1]; len(rest) > 0; {
		e, r, ok := bsoncore.ReadElement(rest)
		if !ok {
			return nil, errMalformed
		}
		var err error
		if dst, err = appendField(dst, e, top); err != nil {
			return nil, err
		}
		rest = r
	}
	return dst, nil
}

// appendField appends e to dst by the rules of appendFields.
func appendField(dst []byte, e bsoncore.Element, top bool) ([]byte, error) {
	key, v := e.Key(), e.Value()
	switch {
	case top && dropped(key):
		return dst, nil
	case key == "pwd" && v.Type == bsoncore.TypeString:
		return bsoncore.AppendStringElement(dst, key, masked), nil
	case top && key == "documents" && v.Type == bsoncore.TypeArray:
		return bsoncore.AppendInt32Element(dst, key, count(v.Data)), nil
	case len(dst)+len(e) > maxTextBSON:
		return nil, ErrTextTooLarge
	case hasPwd(v):
		return appendNested(dst, key, v)
	}
	return append(dst, e...), nil
}

// hasPwd reports whether the document, array or code-with-scope scope v may
// hold a pwd field.
func hasPwd(v bsoncore.Value) bool {
	switch v.Type {
	case bsoncore.TypeEmbeddedDocument, bsoncore.TypeArray, bsoncore.TypeCodeWithScope:
		return bytes.Contains(v.Data, pwdKey)
	}
	return false
}

// appendNested appends the document, array or code with scope v under key
// with pwd masked.
func appendNested(dst []byte, key string, v bsoncore.Value) ([]byte, error) {
	dst = bsoncore.AppendHeader(dst, v.Type, key)
	at, doc := len(dst), v.Data
	if v.Type == bsoncore.TypeCodeWithScope {
		n := scopeAt(doc)
		if n < 0 {
			return nil, errMalformed
		}
		dst, doc = append(dst, doc[:n]...), doc[n:] // total (set below) and code
	}
	start := int32(len(dst)) //nolint:gosec // bounded by MaxMessage
	dst, err := appendFields(append(dst, 0, 0, 0, 0), doc, false)
	if err != nil {
		return nil, err
	}
	dst, _ = bsoncore.AppendDocumentEnd(dst, start)
	if v.Type == bsoncore.TypeCodeWithScope {
		le.PutUint32(dst[at:], uint32(len(dst)-at)) //nolint:gosec // bounded by MaxMessage
	}
	return dst, nil
}

// scopeAt is the offset of the scope in a code-with-scope value, -1 if the
// code string does not fit.
func scopeAt(b []byte) int {
	if len(b) < 8 {
		return -1
	}
	n := int(i32(b[4:]))
	if n < 1 || 8+n+5 > len(b) {
		return -1
	}
	return 8 + n
}

// count is the number of elements of a validated array.
func count(arr []byte) int32 {
	var n int32
	for rest := arr[4 : len(arr)-1]; len(rest) > 0; n++ {
		_, r, ok := bsoncore.ReadElement(rest)
		if !ok {
			break
		}
		rest = r
	}
	return n
}
